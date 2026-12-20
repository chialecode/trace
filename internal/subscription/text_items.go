package subscription

import (
	"errors"
	"strings"

	"trace.invalid/trace/internal/library"
)

// SaveTextItem commits the offline copy and all automatic download exclusions
// before the library can remove any registered files.
func (m *Manager) SaveTextItem(item library.ItemMetadata, targets []string) error {
	_, uid := library.NormalizeAuthorUID(item.Site, item.Author.UID, item.Author.Mid)
	if item.Via != nil && item.Via.UID != "" {
		uid = item.Via.UID
	}
	if uid == "" || len(targets) == 0 {
		return errors.New("无法识别条目来源")
	}
	var lines []string
	add := func(text string) {
		if strings.TrimSpace(text) != "" {
			lines = append(lines, text)
		}
	}
	add(item.Text)
	if item.Desc != item.Text {
		add(item.Desc)
	}
	if item.Article != nil {
		add(item.Article.Title)
		add(item.Article.PlainText)
	}
	for _, part := range item.Parts {
		add(part.Title)
	}
	for _, revision := range item.TextHistory {
		add(revision.Title)
		add(revision.Desc)
	}
	for _, part := range item.Thread {
		add(part.Text)
	}
	for origin := item.Origin; origin != nil; origin = origin.Origin {
		add(origin.Author.Name)
		add(origin.Title)
		add(origin.Text)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	tx, err := m.updatesDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT OR REPLACE INTO text_items(item_key,site,owner_uid,author_name,title,body,pub_ts,forward,page_url) VALUES(?,?,?,?,?,?,?,?,?)`, item.ItemKey, item.Site, uid, item.Author.Name, item.Title, strings.Join(lines, "\n"), item.PubTs, item.IsForwardContent(), item.URL)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM text_targets WHERE item_key=?", item.ItemKey); err != nil {
		return err
	}
	for _, key := range targets {
		for _, alias := range cacheExclusionLookupKeys(key) {
			if _, err = tx.Exec("INSERT OR IGNORE INTO text_targets(item_key,target) VALUES(?,?)", item.ItemKey, alias); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (m *Manager) IsTextTarget(key string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var found bool
	err := m.updatesDB.QueryRow("SELECT EXISTS(SELECT 1 FROM text_targets WHERE target=?)", key).Scan(&found)
	return found, err
}

// Keep the last offline text copy until the media is available again.
func (m *Manager) RestoreTextItem(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.updatesDB.Exec("DELETE FROM text_targets WHERE item_key=?", key)
	return err
}

// CompleteTextItem retires the offline copy only after a successful recache.
func (m *Manager) CompleteTextItem(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updatesDB == nil {
		return nil
	}
	tx, err := m.updatesDB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, alias := range cacheExclusionLookupKeys(key) {
		if _, err := tx.Exec("DELETE FROM text_targets WHERE item_key=?", alias); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM text_items WHERE item_key=?", alias); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (m *Manager) TextPage(req library.FeedPageRequest) (library.FeedPageResult, error) {
	var page library.FeedPageResult
	var owners []string
	var args []any
	for _, ref := range req.AuthorRefs {
		owners = append(owners, "(site=? AND owner_uid=?)")
		args = append(args, ref.Site, ref.UID)
	}
	q := `SELECT item_key,site,owner_uid,author_name,title,body,pub_ts,page_url,
 EXISTS (SELECT 1 FROM text_targets t WHERE t.item_key=text_items.item_key) AS marked
 FROM text_items WHERE 1`
	if len(owners) > 0 {
		q += " AND marked AND (" + strings.Join(owners, " OR ") + ")"
	}
	if req.Since != 0 {
		q += " AND pub_ts>=?"
		args = append(args, req.Since)
	}
	if req.Until != 0 {
		q += " AND pub_ts<?"
		args = append(args, req.Until)
	}
	if req.WeiboType != "" {
		q += " AND site='weibo' AND forward=?"
		args = append(args, req.WeiboType == "forward")
	}
	if req.Cursor != nil {
		q += " AND (pub_ts,item_key)<(?,?)"
		args = append(args, req.Cursor.PubTs, req.Cursor.Key)
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 30
	}
	q += " ORDER BY pub_ts DESC,item_key DESC LIMIT ?"
	args = append(args, limit+1)
	m.mu.Lock()
	defer m.mu.Unlock()
	rows, err := m.updatesDB.Query(q, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(page.Items) == limit {
			page.HasMore = true
			break
		}
		var marked bool
		var e library.FeedEntry
		if err := rows.Scan(&e.ItemKey, &e.Site, &e.AuthorUID, &e.AuthorName, &e.Title, &e.Summary, &e.PubTs, &e.CanonicalURL, &marked); err != nil {
			return page, err
		}
		if marked {
			e.CacheStatus = "text_only"
		}
		e.FeedKey = e.ItemKey
		_, tail, _ := strings.Cut(e.ItemKey, ":")
		e.Kind, e.RawID, _ = strings.Cut(tail, ":")
		page.Items = append(page.Items, e)
	}
	return page, rows.Err()
}
