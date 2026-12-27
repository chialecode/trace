package library

import (
	"slices"
	"sort"
	"strconv"
	"strings"
)

type Statistics struct {
	Items   int          `json:"items"`
	Bytes   int64        `json:"bytes"`
	Authors []ItemAuthor `json:"authors"`
}

func cloneStatistics(in Statistics) Statistics {
	return Statistics{
		Items:   in.Items,
		Bytes:   in.Bytes,
		Authors: slices.Clone(in.Authors),
	}
}

func (s *Store) Statistics() (Statistics, error) {
	for {
		fp, err := s.readCatalogFingerprint()
		if err != nil {
			return Statistics{}, err
		}

		s.aggCacheMu.Lock()
		if s.statsCacheValid && s.statsCacheFP == fp {
			cached := cloneStatistics(s.statsCache)
			s.aggCacheMu.Unlock()
			return cached, nil
		}
		if s.statsFlight != nil {
			flight := s.statsFlight
			sameFP := flight.startFP == fp
			s.aggCacheMu.Unlock()
			<-flight.done
			if sameFP {
				return cloneStatistics(flight.res), flight.err
			}
			continue
		}
		flight := &statsSingleflight{
			startFP: fp,
			done:    make(chan struct{}),
		}
		s.statsFlight = flight
		s.aggCacheMu.Unlock()

		var (
			stats Statistics
			endFP catalogFingerprint
			cErr  error
		)
		func() {
			defer func() {
				s.aggCacheMu.Lock()
				flight.res = stats
				flight.err = cErr
				if cErr == nil && endFP == fp {
					s.statsCache = cloneStatistics(stats)
					s.statsCacheFP = fp
					s.statsCacheValid = true
				}
				s.statsFlight = nil
				close(flight.done)
				s.aggCacheMu.Unlock()
			}()
			stats, endFP, cErr = s.computeStatisticsChunked()
		}()
		return cloneStatistics(stats), cErr
	}
}

func (s *Store) computeStatisticsChunked() (Statistics, catalogFingerprint, error) {
	// A collaboration or forwarded video cached under another creator's folder is
	// listed under that creator in the media library, not under the uploader (DEC-056, DEC-061).
	const chunkQuery = `
		SELECT site, owner_uid, MAX(owner_mid), MAX(owner_name), MAX(owner_face), COALESCE(MAX(pub_ts), 0), COUNT(*), COALESCE(SUM(total_bytes), 0)
		FROM (
			SELECT site, CASE WHEN kind = 'live' AND status = 'recording' THEN 0 ELSE pub_ts END AS pub_ts, total_bytes,
				CASE WHEN ` + viaOwnerFastSQL + ` THEN ` + viaUIDSQL + ` ELSE author_uid END AS owner_uid,
				CASE WHEN ` + viaOwnerFastSQL + ` THEN 0 ELSE mid END AS owner_mid,
				CASE WHEN ` + viaOwnerFastSQL + ` THEN COALESCE(json_extract(json_data, '$.via.name'), '') ELSE author_name END AS owner_name,
				CASE WHEN ` + viaOwnerFastSQL + ` THEN '' ELSE author_face END AS owner_face
			FROM library_items
			WHERE rowid >= ? AND rowid <= ?
		)
		GROUP BY site, owner_uid
	`

	chunkSize := int64(s.rawScanChunkSize())
	boundaryHook := loadChunkScanBoundaryHook()
	var stats Statistics
	byAuthor := make(map[string]ItemAuthor)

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
			return Statistics{}, catalogFingerprint{}, cErr
		}
		if !hasChunk {
			var fpErr error
			endFP, fpErr = s.readCatalogFingerprintLocked()
			s.mu.RUnlock()
			if fpErr != nil {
				return Statistics{}, catalogFingerprint{}, fpErr
			}
			break
		}

		rows, qErr := s.db.Query(chunkQuery, nextRowID, chunkEnd)
		if qErr != nil {
			s.mu.RUnlock()
			return Statistics{}, catalogFingerprint{}, qErr
		}
		var scanErr error
		for rows.Next() {
			var (
				siteID, ownerUID, ownerName, ownerFace string
				ownerMid, maxPubTs, sumBytes           int64
				cnt                                    int
			)
			if sErr := rows.Scan(&siteID, &ownerUID, &ownerMid, &ownerName, &ownerFace, &maxPubTs, &cnt, &sumBytes); sErr != nil {
				scanErr = sErr
				break
			}
			stats.Items += cnt
			stats.Bytes += sumBytes
			if ownerUID == "" {
				continue
			}
			key := siteID + "\x00" + ownerUID
			if cur, exists := byAuthor[key]; exists {
				if ownerMid > cur.Mid {
					cur.Mid = ownerMid
				}
				if ownerName > cur.Name {
					cur.Name = ownerName
				}
				if ownerFace > cur.Face {
					cur.Face = ownerFace
				}
				if maxPubTs > cur.LatestPubTs {
					cur.LatestPubTs = maxPubTs
				}
				cur.ItemCount += cnt
				cur.TotalBytes += sumBytes
				byAuthor[key] = cur
			} else {
				byAuthor[key] = ItemAuthor{
					Site:        siteID,
					UID:         ownerUID,
					Mid:         ownerMid,
					Name:        ownerName,
					Face:        ownerFace,
					LatestPubTs: maxPubTs,
					ItemCount:   cnt,
					TotalBytes:  sumBytes,
				}
			}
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
			return Statistics{}, catalogFingerprint{}, scanErr
		}
		if fpErr != nil {
			return Statistics{}, catalogFingerprint{}, fpErr
		}

		chunkIdx++
		cursor = chunkEnd
		hasCursor = true
		if done {
			break
		}
		if boundaryHook != nil {
			boundaryHook("Statistics", chunkIdx)
		}
	}

	if len(byAuthor) > 0 {
		stats.Authors = make([]ItemAuthor, 0, len(byAuthor))
		for _, author := range byAuthor {
			if author.Site == "bilibili" && author.Mid <= 0 {
				if n, convErr := strconv.ParseInt(author.UID, 10, 64); convErr == nil && n > 0 {
					author.Mid = n
				}
			}
			stats.Authors = append(stats.Authors, author)
		}
		sort.Slice(stats.Authors, func(i, j int) bool {
			if stats.Authors[i].Name != stats.Authors[j].Name {
				return stats.Authors[i].Name < stats.Authors[j].Name
			}
			if stats.Authors[i].Site != stats.Authors[j].Site {
				return stats.Authors[i].Site < stats.Authors[j].Site
			}
			return stats.Authors[i].UID < stats.Authors[j].UID
		})
	}
	return stats, endFP, nil
}

// collabSQL matches library_items rows that are collaboration videos cached
// for a member other than the uploader (DEC-056).
const collabSQL = "(COALESCE(json_extract(json_data, '$.via.reason'), '') = '" + ViaCollab + "' AND COALESCE(" + viaUIDSQL + ", '') != '')"

// viaForwardSQL matches library_items rows cached solely because another
// creator forwarded them (stored in the forwarder's forwards/ folder, DEC-056).
const viaForwardSQL = "(COALESCE(json_extract(json_data, '$.via.reason'), '') = '" + ViaForward + "' AND COALESCE(" + viaUIDSQL + ", '') != '')"

// viaOwnerSQL matches library_items rows stored under via.uid's folder
// (collaboration videos and forwarded content, DEC-056, DEC-061, DEC-063).
const viaOwnerSQL = "(COALESCE(json_extract(json_data, '$.via.reason'), '') IN ('" + ViaCollab + "', '" + ViaForward + "') AND COALESCE(" + viaUIDSQL + ", '') != '')"

// Fast variants short-circuit JSON parsing when json_data does not contain "via".
const (
	viaForwardFastSQL = `(INSTR(json_data, '"via"') > 0 AND ` + viaForwardSQL + `)`
	viaOwnerFastSQL   = `(INSTR(json_data, '"via"') > 0 AND ` + viaOwnerSQL + `)`
)

// LatestPubByAuthor returns the newest cached pub_ts for each (site, author_uid)
// across library_items and cached feed_items, supporting multi-site HomeSeen baselines.
func (s *Store) LatestPubByAuthor() ([]ItemAuthor, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`
		SELECT site, author_uid, MAX(mid), MAX(author_name), MAX(author_face), COALESCE(MAX(pub_ts), 0)
		FROM (
			SELECT site, author_uid, mid, author_name, author_face, pub_ts
			FROM library_items
			WHERE author_uid != '' AND pub_ts > 0 AND NOT (kind = 'live' AND status = 'recording') AND NOT ` + viaForwardSQL + `
			UNION ALL
			SELECT site, ` + viaUIDSQL + `, 0, COALESCE(json_extract(json_data, '$.via.name'), ''), '', pub_ts
			FROM library_items
			WHERE ` + viaOwnerSQL + ` AND pub_ts > 0 AND NOT (kind = 'live' AND status = 'recording')
			UNION ALL
			SELECT site, author_uid, mid, author_name, author_face, pub_ts
			FROM feed_items
			WHERE cached = 1 AND author_uid != '' AND pub_ts > 0 AND NOT (kind = 'live' AND cache_status = 'recording')
			  AND NOT (kind = 'video' AND EXISTS (SELECT 1 FROM item_refs r WHERE r.to_key = feed_items.feed_key))
			  AND NOT (item_key != '' AND EXISTS (SELECT 1 FROM library_items li WHERE li.item_key = feed_items.item_key AND COALESCE(json_extract(li.json_data, '$.via.reason'), '') = '` + ViaForward + `' AND COALESCE(json_extract(li.json_data, '$.via.uid'), '') != '' AND json_extract(li.json_data, '$.via.uid') != feed_items.author_uid))
		)
		GROUP BY site, author_uid
		ORDER BY 6 DESC, site, author_uid
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ItemAuthor
	for rows.Next() {
		var au ItemAuthor
		if err := rows.Scan(&au.Site, &au.UID, &au.Mid, &au.Name, &au.Face, &au.LatestPubTs); err != nil {
			return nil, err
		}
		if au.Site == "bilibili" && au.Mid <= 0 {
			if n, convErr := strconv.ParseInt(au.UID, 10, 64); convErr == nil && n > 0 {
				au.Mid = n
			}
		}
		out = append(out, au)
	}
	return out, rows.Err()
}

// DistinctAuthorRefs returns every distinct (site, uid) referenced as either
// the publisher (author) or the via target of any cached item in library_items.
func (s *Store) DistinctAuthorRefs() ([]AuthorRef, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`
		SELECT DISTINCT
			site,
			author_uid,
			mid,
			COALESCE(json_extract(json_data, '$.via.site'), ''),
			COALESCE(json_extract(json_data, '$.via.uid'), '')
		FROM library_items
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]bool)
	var out []AuthorRef
	add := func(siteID, uid string, mid int64) {
		normSite, normUID := NormalizeAuthorUID(siteID, uid, mid)
		if normSite == "" || normUID == "" {
			return
		}
		k := normSite + ":" + normUID
		if !seen[k] {
			seen[k] = true
			out = append(out, AuthorRef{Site: normSite, UID: normUID})
		}
	}
	for rows.Next() {
		var siteID, authorUID, viaSite, viaUID string
		var mid int64
		if err := rows.Scan(&siteID, &authorUID, &mid, &viaSite, &viaUID); err != nil {
			return nil, err
		}
		add(siteID, authorUID, mid)
		if strings.TrimSpace(viaUID) != "" {
			if strings.TrimSpace(viaSite) == "" {
				viaSite = siteID
			}
			add(viaSite, viaUID, 0)
		}
	}
	return out, rows.Err()
}
