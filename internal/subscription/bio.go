package subscription

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// BioVersion is an observed account description, numbered independently per account.
type BioVersion struct {
	Version    int
	Latest     int
	ObservedAt string
	Text       string
	Website    string
}

// RecordBio appends only changes relative to the last observation. An explicit
// empty description can supersede a nonempty one. Never record an empty baseline.
func (m *Manager) RecordBio(siteID, uid, text, website string) error {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.ownerOfLocked(siteID, uid); !ok {
		return nil
	}
	last, err := m.bioVersionLocked(siteID, uid, 0)
	if err != nil || (last.Text == text && last.Website == website) {
		return err
	}
	// Unlink retention must work before the first scheduled check.
	tx, err := m.updatesDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT OR IGNORE INTO account_state (site,uid) VALUES (?,?)`, siteID, uid); err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO account_bio (site,uid,version,observed_at,body,website) VALUES (?,?,?,?,?,?)`, siteID, uid, last.Version+1, m.nowFunc().UTC().Format(time.RFC3339), text, website)
	if err != nil {
		return err
	}
	return tx.Commit()
}

var ErrBioVersion = errors.New("未找到该简介版本")
var ErrBioAccount = errors.New("此账号已不在该订阅中")

// Bio returns a single version, or the newest one when version is zero.
func (m *Manager) Bio(subID, siteID, uid string, version int) (BioVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	owner, ok := m.ownerOfLocked(siteID, uid)
	if !ok || owner.ID != subID {
		return BioVersion{}, ErrBioAccount
	}
	return m.bioVersionLocked(siteID, uid, version)
}

func (m *Manager) bioVersionLocked(siteID, uid string, version int) (BioVersion, error) {
	var row BioVersion
	err := m.updatesDB.QueryRow(`WITH latest(n) AS (SELECT MAX(version) FROM account_bio WHERE site=?1 AND uid=?2)
 SELECT version,latest.n,observed_at,body,website FROM account_bio,latest
 WHERE site=?1 AND uid=?2 AND version=COALESCE(NULLIF(?3,0),latest.n)`, siteID, uid, version).Scan(&row.Version, &row.Latest, &row.ObservedAt, &row.Text, &row.Website)
	if errors.Is(err, sql.ErrNoRows) {
		if version != 0 {
			return BioVersion{}, ErrBioVersion
		}
		return BioVersion{}, nil
	}
	return row, err
}
