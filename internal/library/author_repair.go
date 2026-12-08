package library

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/chialecode/trace/internal/storage"
)

// IsPlaceholderBilibiliAuthorName reports whether name is empty or the
// last-resort Bilibili UID placeholder ("UID <mid>") for the given mid.
func IsPlaceholderBilibiliAuthorName(name string, mid int64) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return true
	}
	if mid > 0 && trimmed == "UID "+strconv.FormatInt(mid, 10) {
		return true
	}
	return false
}

// IsPlaceholderAuthorName reports whether name is empty or a known placeholder
// author name for the given site and author identifier.
func IsPlaceholderAuthorName(siteID, authorUID string, mid int64, name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return true
	}
	normSite := strings.ToLower(strings.TrimSpace(siteID))
	if normSite == "" || normSite == "bilibili" {
		if mid <= 0 && strings.TrimSpace(authorUID) != "" {
			if parsed, err := strconv.ParseInt(strings.TrimSpace(authorUID), 10, 64); err == nil && parsed > 0 {
				mid = parsed
			}
		}
		return IsPlaceholderBilibiliAuthorName(trimmed, mid)
	}
	return false
}

// LookupKnownAuthor searches local library_items and feed_items for a known
// non-placeholder author name and non-empty face URL for the given creator.
// It uses only the SQLite index and performs no disk or network I/O.
func (s *Store) LookupKnownAuthor(siteID, authorUID string, mid int64) (name, face string) {
	if s == nil {
		return "", ""
	}
	normSite := strings.ToLower(strings.TrimSpace(siteID))
	if normSite == "" {
		normSite = "bilibili"
	}
	_, normUID := NormalizeAuthorUID(normSite, authorUID, mid)
	if normSite == "bilibili" && mid <= 0 && normUID != "" {
		if parsed, err := strconv.ParseInt(normUID, 10, 64); err == nil && parsed > 0 {
			mid = parsed
		}
	}
	if normSite == "bilibili" && mid <= 0 && normUID == "" {
		return "", ""
	}
	if normSite != "bilibili" && normUID == "" {
		return "", ""
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lookupKnownAuthorLocked(normSite, normUID, mid)
}

func (s *Store) lookupKnownAuthorLocked(normSite, normUID string, mid int64) (name, face string) {
	merge := func(candName, candFace string) {
		candName = strings.TrimSpace(candName)
		candFace = strings.TrimSpace(candFace)
		if name == "" && !IsPlaceholderAuthorName(normSite, normUID, mid, candName) {
			name = candName
		}
		if face == "" && candFace != "" {
			face = candFace
		}
	}

	queryTable := func(table, orderCol string) {
		var rows *sql.Rows
		var err error
		if normSite == "bilibili" && mid > 0 {
			placeholder := "UID " + strconv.FormatInt(mid, 10)
			rows, err = s.db.Query(
				fmt.Sprintf(`
					SELECT author_name, author_face
					FROM %s
					WHERE site = 'bilibili'
					  AND (mid = ? OR (author_uid != '' AND author_uid = ?))
					  AND (
					      (author_name != '' AND author_name != ?)
					      OR author_face != ''
					  )
					ORDER BY
					  CASE WHEN author_name != '' AND author_name != ? AND author_face != '' THEN 0
					       WHEN author_name != '' AND author_name != ? THEN 1
					       ELSE 2 END,
					  pub_ts DESC,
					  %s DESC
					LIMIT 5
				`, table, orderCol),
				mid, normUID, placeholder, placeholder, placeholder,
			)
		} else {
			rows, err = s.db.Query(
				fmt.Sprintf(`
					SELECT author_name, author_face
					FROM %s
					WHERE site = ?
					  AND author_uid = ?
					  AND (author_name != '' OR author_face != '')
					ORDER BY
					  CASE WHEN author_name != '' AND author_face != '' THEN 0
					       WHEN author_name != '' THEN 1
					       ELSE 2 END,
					  pub_ts DESC,
					  %s DESC
					LIMIT 5
				`, table, orderCol),
				normSite, normUID,
			)
		}
		if err != nil {
			return
		}
		defer rows.Close()
		for rows.Next() {
			var n, f string
			if scanErr := rows.Scan(&n, &f); scanErr != nil {
				continue
			}
			merge(n, f)
			if name != "" && face != "" {
				return
			}
		}
	}

	queryTable("library_items", "cached_at")
	if name == "" || face == "" {
		queryTable("feed_items", "discovered_at")
	}
	return name, face
}

type placeholderLibCandidate struct {
	itemKey   string
	mid       int64
	authorUID string
}

type placeholderFeedCandidate struct {
	feedKey   string
	mid       int64
	authorUID string
}

// RepairPlaceholderAuthorNames replaces persisted Bilibili placeholder author
// names (empty or "UID <mid>") in non-recording library items (updating item.json,
// library_items, and feed_items) and feed rows using resolve and known local
// author records. Active "recording" items on disk are never modified so live
// checkpoints cannot race. The operation is idempotent and makes zero network calls.
func (s *Store) RepairPlaceholderAuthorNames(resolve func(siteID string, mid int64, authorUID string) (name, face string)) (int, error) {
	if s == nil {
		return 0, nil
	}

	resolveBest := func(mid int64, authorUID string) (string, string) {
		var name, face string
		if resolve != nil {
			candName, candFace := resolve("bilibili", mid, authorUID)
			candName = strings.TrimSpace(candName)
			candFace = stripURLQueryAndFragment(candFace)
			if !IsPlaceholderBilibiliAuthorName(candName, mid) {
				name = candName
			}
			if candFace != "" {
				face = candFace
			}
		}
		if name == "" || face == "" {
			libName, libFace := s.LookupKnownAuthor("bilibili", authorUID, mid)
			if name == "" && !IsPlaceholderBilibiliAuthorName(libName, mid) {
				name = strings.TrimSpace(libName)
			}
			if face == "" && strings.TrimSpace(libFace) != "" {
				face = stripURLQueryAndFragment(libFace)
			}
		}
		return name, face
	}

	// Phase 1: snapshot non-recording Bilibili library items with placeholder author names.
	s.mu.RLock()
	libCandidates, err := s.listPlaceholderLibraryItemsLocked()
	s.mu.RUnlock()
	if err != nil {
		return 0, err
	}

	repaired := 0
	for _, cand := range libCandidates {
		name, face := resolveBest(cand.mid, cand.authorUID)
		if name == "" {
			continue
		}
		changed, rErr := s.repairSingleLibraryItemAuthor(cand.itemKey, name, face)
		if rErr != nil {
			return repaired, rErr
		}
		if changed {
			repaired++
		}
	}

	// Phase 2: repair any remaining Bilibili feed_items rows with placeholder author names
	// (e.g. feed-only entries, deleted library entries, or drifted feed rows).
	s.mu.RLock()
	feedCandidates, err := s.listPlaceholderFeedItemsLocked()
	s.mu.RUnlock()
	if err != nil {
		return repaired, err
	}
	if len(feedCandidates) == 0 {
		return repaired, nil
	}

	type feedPatch struct {
		feedKey string
		mid     int64
		name    string
		face    string
	}
	patches := make([]feedPatch, 0, len(feedCandidates))
	for _, cand := range feedCandidates {
		name, face := resolveBest(cand.mid, cand.authorUID)
		if name == "" {
			continue
		}
		patches = append(patches, feedPatch{
			feedKey: cand.feedKey,
			mid:     cand.mid,
			name:    name,
			face:    face,
		})
	}
	if len(patches) == 0 {
		return repaired, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return repaired, err
	}
	defer tx.Rollback()

	feedUpdated := 0
	for _, p := range patches {
		res, execErr := tx.Exec(`
			UPDATE feed_items
			SET author_name = ?,
			    author_face = CASE WHEN author_face = '' AND ? != '' THEN ? ELSE author_face END
			WHERE feed_key = ?
			  AND site = 'bilibili'
			  AND mid = ?
			  AND (author_name = '' OR author_name = ('UID ' || CAST(mid AS TEXT)))
		`, p.name, p.face, p.face, p.feedKey, p.mid)
		if execErr != nil {
			return repaired, execErr
		}
		if n, _ := res.RowsAffected(); n > 0 {
			feedUpdated += int(n)
		}
	}
	if err := tx.Commit(); err != nil {
		return repaired, err
	}
	if feedUpdated > 0 {
		s.mutationSeq++
		repaired += feedUpdated
	}
	return repaired, nil
}

func (s *Store) listPlaceholderLibraryItemsLocked() ([]placeholderLibCandidate, error) {
	rows, err := s.db.Query(`
		SELECT item_key, mid, author_uid
		FROM library_items
		WHERE site = 'bilibili'
		  AND mid > 0
		  AND status != 'recording'
		  AND ` + notArchivedSnapshotSQL + `
		  AND (author_name = '' OR author_name = ('UID ' || CAST(mid AS TEXT)))
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []placeholderLibCandidate
	for rows.Next() {
		var c placeholderLibCandidate
		if err := rows.Scan(&c.itemKey, &c.mid, &c.authorUID); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) listPlaceholderFeedItemsLocked() ([]placeholderFeedCandidate, error) {
	rows, err := s.db.Query(`
		SELECT f.feed_key, f.mid, f.author_uid
		FROM feed_items f
		LEFT JOIN library_items l ON l.item_key = f.feed_key
		WHERE f.site = 'bilibili'
		  AND f.mid > 0
		  AND (f.author_name = '' OR f.author_name = ('UID ' || CAST(f.mid AS TEXT)))
		  AND (l.item_key IS NULL OR COALESCE(json_extract(l.json_data, '$.archivedOf'), '') = '')
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []placeholderFeedCandidate
	for rows.Next() {
		var c placeholderFeedCandidate
		if err := rows.Scan(&c.feedKey, &c.mid, &c.authorUID); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) repairSingleLibraryItemAuthor(itemKey, resolvedName, resolvedFace string) (bool, error) {
	var repaired bool
	err := s.withItemDirWriteLock(itemKey, func(meta ItemMetadata, ok bool) error {
		if !ok {
			return nil
		}
		if meta.Site != "bilibili" || meta.Status == "recording" || meta.IsArchivedSnapshot() {
			return nil
		}
		if !IsPlaceholderBilibiliAuthorName(meta.Author.Name, meta.Author.Mid) {
			return nil
		}
		if meta.ItemDir == "" {
			return nil
		}

		itemJSONPath := filepath.Join(meta.ItemDir, "item.json")
		writeDisk := true
		if raw, rErr := os.ReadFile(itemJSONPath); rErr == nil {
			diskMeta, pErr := ParseItemMetadata(raw)
			if pErr != nil || diskMeta.ItemKey != meta.ItemKey || diskMeta.Status == "recording" || diskMeta.IsArchivedSnapshot() {
				return nil
			}
			// Start from the on-disk manifest while preserving indexed runtime fields.
			diskMeta.ItemDir = meta.ItemDir
			diskMeta.Status = meta.Status
			diskMeta.TotalBytes = meta.TotalBytes
			diskMeta.UpgradeAvailable = meta.UpgradeAvailable
			diskMeta.UpgradeHint = meta.UpgradeHint
			meta = diskMeta
			if !IsPlaceholderBilibiliAuthorName(meta.Author.Name, meta.Author.Mid) {
				// Disk already has the real name; just sync SQLite index + feed row.
				writeDisk = false
			}
		} else if os.IsNotExist(rErr) {
			if !s.allowMovedFiles {
				return nil
			}
			writeDisk = false
		} else {
			return rErr
		}

		if IsPlaceholderBilibiliAuthorName(meta.Author.Name, meta.Author.Mid) {
			meta.Author.Name = resolvedName
		}
		if strings.TrimSpace(meta.Author.Face) == "" && resolvedFace != "" {
			meta.Author.Face = resolvedFace
		}
		SanitizeItemMetadata(&meta)

		if writeDisk {
			if err := storage.WriteJSONAtomic(itemJSONPath, meta, 0o600); err != nil {
				return err
			}
		}
		if err := s.upsertItemRowLocked(meta); err != nil {
			return err
		}
		s.mutationSeq++
		repaired = true
		return nil
	})
	return repaired, err
}
