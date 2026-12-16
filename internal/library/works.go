package library

import (
	"strings"
	"time"
)

// CountCachedWorks returns, for each account, how many of its works are in the
// library (DEC-061): on Bilibili its videos, including collaboration videos
// cached for it under its folder; on Douyin its videos and notes; on Weibo its
// posts and standalone videos (including items cached via this creator); on X
// its posts (including forwarded/quoted posts cached via this creator). Keys
// are "site:uid". It reads only the local index in a single grouped query.
func (s *Store) CountCachedWorks(refs []AuthorRef) (map[string]int, error) {
	out := make(map[string]int, len(refs))
	wanted := make(map[string]bool, len(refs))
	for _, r := range refs {
		siteID := strings.ToLower(strings.TrimSpace(r.Site))
		uid := strings.TrimSpace(r.UID)
		if siteID == "" || uid == "" {
			continue
		}
		switch siteID {
		case "bilibili", "douyin", "weibo", "x":
		default:
			continue
		}
		key := siteID + ":" + uid
		if !wanted[key] {
			wanted[key] = true
			out[key] = 0
		}
	}
	if len(wanted) == 0 {
		return out, nil
	}

	allCounts, err := s.allCachedWorksCounts()
	if err != nil {
		return out, err
	}
	for key := range wanted {
		if n, ok := allCounts[key]; ok {
			out[key] = n
		}
	}
	return out, nil
}

func (s *Store) allCachedWorksCounts() (map[string]int, error) {
	for {
		fp, err := s.readCatalogFingerprint()
		if err != nil {
			return nil, err
		}

		s.aggCacheMu.Lock()
		if s.worksCountValid && s.worksCountFP == fp {
			cached := s.worksCountCache
			s.aggCacheMu.Unlock()
			return cached, nil
		}
		if s.worksCountFlight != nil {
			flight := s.worksCountFlight
			sameFP := flight.startFP == fp
			s.aggCacheMu.Unlock()
			<-flight.done
			if sameFP {
				return flight.res, flight.err
			}
			continue
		}
		flight := &worksCountSingleflight{
			startFP: fp,
			done:    make(chan struct{}),
		}
		s.worksCountFlight = flight
		s.aggCacheMu.Unlock()

		var (
			counts map[string]int
			endFP  catalogFingerprint
			cErr   error
		)
		func() {
			defer func() {
				s.aggCacheMu.Lock()
				flight.res = counts
				flight.err = cErr
				if cErr == nil && endFP == fp {
					s.worksCountCache = counts
					s.worksCountFP = fp
					s.worksCountValid = true
				}
				s.worksCountFlight = nil
				close(flight.done)
				s.aggCacheMu.Unlock()
			}()
			counts, endFP, cErr = s.computeWorksCountChunked()
		}()
		return counts, cErr
	}
}

func (s *Store) computeWorksCountChunked() (map[string]int, catalogFingerprint, error) {
	const qualifyingSiteKindSQL = `(
		(site = 'bilibili' AND kind = 'video')
		OR (site = 'douyin' AND kind IN ('video', 'dynamic'))
		OR (site = 'weibo' AND kind IN ('video', 'dynamic'))
		OR (site = 'x' AND kind = 'dynamic')
	)`
	const chunkQuery = `
		SELECT site, owner_uid, COUNT(*)
		FROM (
			SELECT site, author_uid AS owner_uid
			FROM library_items
			WHERE rowid >= ? AND rowid <= ?
				AND ` + qualifyingSiteKindSQL + `
				AND ` + notArchivedSnapshotFastSQL + `
				AND author_uid != ''
				AND (site = 'douyin' OR NOT ` + viaForwardFastSQL + `)
			UNION ALL
			SELECT site, ` + viaUIDSQL + ` AS owner_uid
			FROM library_items
			WHERE rowid >= ? AND rowid <= ?
				AND INSTR(json_data, '"via"') > 0
				AND ` + qualifyingSiteKindSQL + `
				AND ` + notArchivedSnapshotFastSQL + `
				AND (
					(site IN ('bilibili', 'douyin') AND ` + collabSQL + ` AND ` + viaUIDSQL + ` != author_uid)
					OR (site IN ('weibo', 'x') AND (` + viaForwardSQL + ` OR (` + collabSQL + ` AND ` + viaUIDSQL + ` != author_uid)))
				)
		)
		GROUP BY site, owner_uid
	`

	chunkSize := int64(s.rawScanChunkSize())
	boundaryHook := loadChunkScanBoundaryHook()
	counts := make(map[string]int)

	var (
		cursor    int64
		hasCursor bool
		chunkIdx  int
		endFP     catalogFingerprint
	)
	for {
		s.mu.RLock()
		nextRowID, chunkEnd, hasChunk, done, cErr := s.nextRowIDChunkLocked(hasCursor, cursor, chunkSize)
		if cErr != nil {
			s.mu.RUnlock()
			return nil, catalogFingerprint{}, cErr
		}
		if !hasChunk {
			var fpErr error
			endFP, fpErr = s.readCatalogFingerprintLocked()
			s.mu.RUnlock()
			if fpErr != nil {
				return nil, catalogFingerprint{}, fpErr
			}
			break
		}

		rows, qErr := s.db.Query(chunkQuery, nextRowID, chunkEnd, nextRowID, chunkEnd)
		if qErr != nil {
			s.mu.RUnlock()
			return nil, catalogFingerprint{}, qErr
		}
		var scanErr error
		for rows.Next() {
			var siteID, ownerUID string
			var n int
			if sErr := rows.Scan(&siteID, &ownerUID, &n); sErr != nil {
				scanErr = sErr
				break
			}
			counts[siteID+":"+ownerUID] += n
		}
		if scanErr == nil {
			scanErr = rows.Err()
		}
		_ = rows.Close()
		var fpErr error
		if scanErr == nil && done {
			endFP, fpErr = s.readCatalogFingerprintLocked()
		}
		s.mu.RUnlock()
		if scanErr != nil {
			return nil, catalogFingerprint{}, scanErr
		}
		if fpErr != nil {
			return nil, catalogFingerprint{}, fpErr
		}

		chunkIdx++
		cursor = chunkEnd
		hasCursor = true
		if done {
			break
		}
		if boundaryHook != nil {
			boundaryHook("CountCachedWorks", chunkIdx)
		}
	}
	return counts, endFP, nil
}

// HasCachedBilibiliDynamics reports whether the local library already contains
// at least one non-archived Bilibili dynamic cached for uid (DEC-096). It reads
// only the SQLite index with zero disk I/O.
func (s *Store) HasCachedBilibiliDynamics(uid string) (bool, error) {
	_, normUID := NormalizeAuthorUID("bilibili", uid, 0)
	if normUID == "" {
		return false, nil
	}
	m, err := s.CachedBilibiliDynamicUIDs([]string{normUID})
	if err != nil {
		return false, err
	}
	return m[normUID], nil
}

// CachedBilibiliDynamicUIDs returns the subset of requested Bilibili UIDs that
// already have at least one non-archived cached dynamic in library.db (DEC-096).
func (s *Store) CachedBilibiliDynamicUIDs(uids []string) (map[string]bool, error) {
	wanted := make(map[string]bool, len(uids))
	for _, raw := range uids {
		_, normUID := NormalizeAuthorUID("bilibili", raw, 0)
		if normUID != "" {
			wanted[normUID] = true
		}
	}
	out := make(map[string]bool, len(wanted))
	if len(wanted) == 0 {
		return out, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`
		SELECT DISTINCT owner_uid
		FROM (
			SELECT author_uid AS owner_uid
			FROM library_items
			WHERE site = 'bilibili' AND kind = 'dynamic'
				AND ` + notArchivedSnapshotSQL + `
				AND author_uid != ''
			UNION
			SELECT ` + viaUIDSQL + ` AS owner_uid
			FROM library_items
			WHERE site = 'bilibili' AND kind = 'dynamic'
				AND ` + notArchivedSnapshotSQL + `
				AND ` + viaUIDSQL + ` != ''
		)
	`)
	if err != nil {
		return out, err
	}
	defer rows.Close()

	for rows.Next() {
		var ownerUID string
		if err := rows.Scan(&ownerUID); err != nil {
			return out, err
		}
		_, normUID := NormalizeAuthorUID("bilibili", ownerUID, 0)
		if wanted[normUID] {
			out[normUID] = true
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	return out, nil
}

// RecentAppClosedLiveAuthors returns the most recent EndedAt timestamp per author
// UID for creators whose latest live recording item on site ended with
// StopReason == "app_closed" at or after since. It reads only indexed SQLite
// metadata with zero disk I/O so startup live polling can prioritize resuming
// interrupted recordings.
func (s *Store) RecentAppClosedLiveAuthors(site string, since time.Time) (map[string]time.Time, error) {
	normSite := strings.ToLower(strings.TrimSpace(site))
	if normSite == "" || s == nil || s.db == nil {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT author_uid,
		        COALESCE(json_extract(json_data, '$.live.stopReason'), ''),
		        COALESCE(json_extract(json_data, '$.live.recordEndedAt'), '')
		 FROM library_items
		 WHERE site = ? AND kind = 'live'
		   AND `+notArchivedSnapshotSQL+`
		   AND author_uid != ''
		 ORDER BY pub_ts DESC, item_key DESC`,
		normSite,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	seen := make(map[string]bool)
	out := make(map[string]time.Time)
	for rows.Next() {
		var authorUID, stopReason, endedAtStr string
		if err := rows.Scan(&authorUID, &stopReason, &endedAtStr); err != nil {
			return nil, err
		}
		authorUID = strings.TrimSpace(authorUID)
		if authorUID == "" || seen[authorUID] {
			continue
		}
		seen[authorUID] = true
		if stopReason != "app_closed" {
			continue
		}
		endedAtStr = strings.TrimSpace(endedAtStr)
		if endedAtStr == "" {
			continue
		}
		endedAt, parseErr := time.Parse(time.RFC3339, endedAtStr)
		if parseErr != nil {
			endedAt, parseErr = time.Parse(time.RFC3339Nano, endedAtStr)
			if parseErr != nil {
				continue
			}
		}
		endedAt = endedAt.UTC()
		if !since.IsZero() && endedAt.Before(since.UTC()) {
			continue
		}
		out[authorUID] = endedAt
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
