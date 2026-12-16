package download

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

const taskSelectColumns = `
	task_id, site, kind, source, target_id, cid, page, title, part_title,
	mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
	status, pause_reason, error_kind, error_message, quality_hint,
	bytes_downloaded, total_bytes, progress, item_key, item_dir,
	files_json, attempts_json, created_at, updated_at, via_json`

const taskSummarySelectColumns = `
	task_id, site, kind, source, target_id, cid, page, title, part_title,
	mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
	status, pause_reason, error_kind, error_message, quality_hint,
	bytes_downloaded, total_bytes, progress, item_key, item_dir,
	created_at, updated_at, via_json`

const taskListOrderSQL = `
	ORDER BY CASE WHEN status IN ('running', 'queued') THEN 0 WHEN status IN ('paused', 'failed', 'partial') THEN 1 ELSE 2 END,
		julianday(updated_at) DESC, rowid DESC`

func (m *Manager) initSchema() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS download_tasks (
			task_id TEXT PRIMARY KEY,
			site TEXT NOT NULL,
			kind TEXT NOT NULL,
			source TEXT NOT NULL DEFAULT 'manual',
			target_id TEXT NOT NULL,
			cid INTEGER NOT NULL DEFAULT 0,
			page INTEGER NOT NULL DEFAULT 1,
			title TEXT NOT NULL DEFAULT '',
			part_title TEXT NOT NULL DEFAULT '',
			mid INTEGER NOT NULL DEFAULT 0,
			author_uid TEXT NOT NULL DEFAULT '',
			author_name TEXT NOT NULL DEFAULT '',
			author_face TEXT NOT NULL DEFAULT '',
			cover_url TEXT NOT NULL DEFAULT '',
			cache_linked_videos INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'queued',
			pause_reason TEXT NOT NULL DEFAULT '',
			error_kind TEXT NOT NULL DEFAULT '',
			error_message TEXT NOT NULL DEFAULT '',
			quality_hint TEXT NOT NULL DEFAULT '',
			bytes_downloaded INTEGER NOT NULL DEFAULT 0,
			total_bytes INTEGER NOT NULL DEFAULT 0,
			progress REAL NOT NULL DEFAULT 0,
			item_key TEXT NOT NULL DEFAULT '',
			item_dir TEXT NOT NULL DEFAULT '',
			files_json TEXT NOT NULL DEFAULT '[]',
			attempts_json TEXT NOT NULL DEFAULT '[]',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);`,
		`CREATE TABLE IF NOT EXISTS task_attempts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id TEXT NOT NULL,
			attempt_time TEXT NOT NULL,
			file_path TEXT NOT NULL,
			offset_bytes INTEGER NOT NULL DEFAULT 0,
			host TEXT NOT NULL DEFAULT '',
			attempt_num INTEGER NOT NULL DEFAULT 1,
			error_kind TEXT NOT NULL DEFAULT '',
			http_status INTEGER NOT NULL DEFAULT 0
		);`,
	}
	for _, q := range stmts {
		if _, err := m.db.Exec(q); err != nil {
			return err
		}
	}
	// Ensure columns exist on databases created before schema additions.
	for _, alter := range []string{
		`ALTER TABLE download_tasks ADD COLUMN source TEXT NOT NULL DEFAULT 'manual'`,
		`ALTER TABLE download_tasks ADD COLUMN author_uid TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE download_tasks ADD COLUMN pause_reason TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE download_tasks ADD COLUMN files_json TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE download_tasks ADD COLUMN attempts_json TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE download_tasks ADD COLUMN via_json TEXT NOT NULL DEFAULT ''`,
	} {
		_, _ = m.db.Exec(alter)
	}
	if _, err := m.db.Exec(`CREATE INDEX IF NOT EXISTS idx_download_tasks_status_updated ON download_tasks(status, updated_at)`); err != nil {
		return err
	}
	return nil
}

func (m *Manager) enqueueSingleTask(in Task) (Task, error) {
	return m.enqueueSingleTaskWithPlan(in, nil)
}

func (m *Manager) enqueueSingleTaskWithPlan(in Task, initialPlan *WorkDownloadPlan) (Task, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.migrationBlocked {
		return Task{}, errCacheMigrationBlocked
	}

	in.Site = strings.ToLower(strings.TrimSpace(in.Site))
	if in.Site == "" {
		in.Site = string(site.Bilibili)
	} else if !site.ID(in.Site).Valid() {
		return Task{}, &site.Error{
			Site:    site.ID(in.Site),
			Kind:    site.ErrKindBadRequest,
			Message: "不支持的下载站点: " + in.Site,
		}
	}
	if in.AuthorUID == "" && in.Mid > 0 && in.Site == string(site.Bilibili) {
		in.AuthorUID = strconv.FormatInt(in.Mid, 10)
	}

	// Deduplicate if an identical task for the same site is already queued or running.
	existing, ok, err := m.findActiveOrQueuedLocked(in.Site, in.Kind, in.TargetID, in.CID)
	if err != nil {
		return Task{}, err
	}
	if ok {
		if initialPlan != nil && existing.Status == "queued" {
			if _, has := m.initialPlans[existing.TaskID]; !has {
				m.initialPlans[existing.TaskID] = *initialPlan
			}
		}
		return existing, nil
	}

	priorRows, err := m.findSupersedableFailedTasksLocked(in.Site, in.Kind, in.TargetID, in.CID)
	if err != nil {
		return Task{}, err
	}

	keptIdentities := make(map[string]bool, len(in.Files))
	for _, f := range in.Files {
		keptIdentities[taskFileIdentity(f.Path)] = true
	}
	inheritedFiles := false
	for _, old := range priorRows {
		if old.ItemDir == "" || (in.ItemDir != "" && !sameTaskDir(old.ItemDir, in.ItemDir)) {
			continue
		}
		pruned, _ := pruneTaskFilesForRetry(old)
		for _, f := range pruned {
			if !taskFileOwned(f) || !taskFileExistsOnDisk(old.ItemDir, f) {
				continue
			}
			id := taskFileIdentity(f.Path)
			if keptIdentities[id] {
				continue
			}
			if in.ItemDir == "" {
				in.ItemDir = old.ItemDir
			}
			in.Files = append(in.Files, f)
			keptIdentities[id] = true
			inheritedFiles = true
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	in.TaskID = "dl-" + hex.EncodeToString(rnd[:])
	in.Status = "queued"
	if in.Source == "" {
		in.Source = "manual"
	}
	in.CreatedAt = now
	in.UpdatedAt = now
	if inheritedFiles {
		recalculateTaskProgress(&in)
	} else {
		in.BytesDownloaded = 0
		in.TotalBytes = 0
		in.Progress = 0
	}

	linkedInt := 0
	if in.CacheLinkedVideos {
		linkedInt = 1
	}

	filesJSON, _ := json.Marshal(in.Files)
	attemptsJSON, _ := json.Marshal(in.Attempts)

	const insertTaskSQL = `
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', '', '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`
	insertArgs := []any{
		in.TaskID, in.Site, in.Kind, in.Source, in.TargetID, in.CID, in.Page, in.Title, in.PartTitle,
		in.Mid, in.AuthorUID, in.AuthorName, in.AuthorFace, in.CoverURL, linkedInt,
		in.Status, in.BytesDownloaded, in.TotalBytes, in.Progress, in.ItemKey, in.ItemDir,
		string(filesJSON), string(attemptsJSON), in.CreatedAt, in.UpdatedAt, viaJSON(in.Via),
	}

	if len(priorRows) > 0 {
		tx, txErr := m.db.Begin()
		if txErr != nil {
			return Task{}, txErr
		}
		defer tx.Rollback()
		for _, old := range priorRows {
			if _, err := tx.Exec(`DELETE FROM task_attempts WHERE task_id = ?`, old.TaskID); err != nil {
				return Task{}, err
			}
			if _, err := tx.Exec(`DELETE FROM download_tasks WHERE task_id = ? AND status IN ('failed', 'partial')`, old.TaskID); err != nil {
				return Task{}, err
			}
		}
		if _, err := tx.Exec(insertTaskSQL, insertArgs...); err != nil {
			return Task{}, err
		}
		if err := tx.Commit(); err != nil {
			return Task{}, err
		}
		for _, old := range priorRows {
			if sameTaskDir(old.ItemDir, in.ItemDir) {
				cleanTaskPartFilesExcluding(old, keptIdentities)
			} else {
				cleanTaskPartFiles(old)
			}
			delete(m.initialPlans, old.TaskID)
			m.clearTaskCachedMetadataLocked(old.TaskID)
			delete(m.manualProbeTasks, old.TaskID)
			delete(m.pendingPrunedCleanups, old.TaskID)
			m.clearTaskResolutionStateLocked(old.TaskID)
			m.taskFaults.Delete(old.TaskID)
			m.clearTaskOutcome(old.TaskID)
		}
		m.notifyMu.Lock()
		for _, old := range priorRows {
			delete(m.lastNotify, old.TaskID)
		}
		m.notifyMu.Unlock()
	} else {
		if _, err := m.db.Exec(insertTaskSQL, insertArgs...); err != nil {
			return Task{}, err
		}
	}
	if initialPlan != nil {
		m.initialPlans[in.TaskID] = *initialPlan
	}
	if in.Source == "manual" && m.siteBackoffFn != nil {
		sid := normalizeDownloadSite(in.Site)
		if inBackoff, until := m.siteBackoffFn(sid); inBackoff && until.After(time.Now().UTC()) {
			if !m.siteHasActiveOrQueuedProbeLocked(sid) {
				if m.manualProbeTasks == nil {
					m.manualProbeTasks = make(map[string]bool)
				}
				m.manualProbeTasks[in.TaskID] = true
			}
		}
	}
	return in, nil
}

// markManualProbeIfBackedOff atomically marks taskID as the site's single-shot
// manual probe before notifyWake when ctx carries site.WithManualProbe(ctx) and
// the site is currently in backoff with no other active/queued probe (DEC-089).
func (m *Manager) markManualProbeIfBackedOff(ctx context.Context, taskID, siteStr string) {
	if !site.IsManualProbe(ctx) || taskID == "" {
		return
	}
	sid := normalizeDownloadSite(siteStr)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.siteBackoffFn == nil {
		return
	}
	if inBackoff, until := m.siteBackoffFn(sid); inBackoff && until.After(time.Now().UTC()) {
		if !m.siteHasActiveOrQueuedProbeLocked(sid) {
			if m.manualProbeTasks == nil {
				m.manualProbeTasks = make(map[string]bool)
			}
			m.manualProbeTasks[taskID] = true
		}
	}
}

// siteHasActiveOrQueuedProbeLocked reports whether sid currently has an in-flight
// manual probe or a queued task already earmarked in manualProbeTasks.
// Caller must hold m.mu.
func (m *Manager) siteHasActiveOrQueuedProbeLocked(sid site.ID) bool {
	if m.activeProbeSite[sid] != "" {
		return true
	}
	if len(m.manualProbeTasks) == 0 || m.db == nil {
		return false
	}
	rows, err := m.db.Query(`SELECT task_id, site FROM download_tasks WHERE status = 'queued'`)
	if err != nil {
		return false
	}
	defer rows.Close()
	queuedSites := make(map[string]site.ID)
	for rows.Next() {
		var id, s string
		if scanErr := rows.Scan(&id, &s); scanErr == nil {
			queuedSites[id] = normalizeDownloadSite(s)
		}
	}
	found := false
	for id := range m.manualProbeTasks {
		qSite, ok := queuedSites[id]
		if !ok {
			delete(m.manualProbeTasks, id)
			continue
		}
		if qSite == sid {
			found = true
		}
	}
	return found
}

func (m *Manager) findActiveOrQueuedLocked(siteID, kind, targetID string, cid int64) (Task, bool, error) {
	row := m.db.QueryRow(`SELECT`+taskSelectColumns+`
		FROM download_tasks
		WHERE site = ? AND kind = ? AND target_id = ? AND cid = ? AND status IN ('queued', 'running')
		LIMIT 1
	`, siteID, kind, targetID, cid)
	t, err := scanTask(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return Task{}, false, nil
		}
		return Task{}, false, err
	}
	return t, true, nil
}

// findSupersedableFailedTasksLocked returns prior non-running failed/partial rows
// for the exact same (site, kind, target_id, cid), ordered newest first, so
// re-enqueuing the target replaces stale failures instead of piling up duplicates.
// Caller must hold m.mu.
func (m *Manager) findSupersedableFailedTasksLocked(siteID, kind, targetID string, cid int64) ([]Task, error) {
	rows, err := m.db.Query(`SELECT`+taskSelectColumns+`
		FROM download_tasks
		WHERE site = ? AND kind = ? AND target_id = ? AND cid = ?
		  AND status IN ('failed', 'partial')
		ORDER BY julianday(updated_at) DESC, rowid DESC
	`, siteID, kind, targetID, cid)
	if err != nil {
		return nil, err
	}
	var out []Task
	for rows.Next() {
		t, scanErr := scanTask(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		if _, running := m.activeRun[t.TaskID]; running {
			continue
		}
		out = append(out, t)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return out, nil
}

func sameTaskDir(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// ListTasks returns active tasks first, then tasks needing action, then finished
// tasks, with the most recently updated task first within each group.
func (m *Manager) ListTasks() ([]Task, error) {
	rows, err := m.db.Query(`SELECT` + taskSelectColumns + `
		FROM download_tasks` + taskListOrderSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m.withTaskFault(t))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i := range out {
		m.fillPartialReason(&out[i])
	}
	m.applyQueuedOrder(out)
	return out, nil
}

// ListTasksSummary returns all tasks in the same order as ListTasks without
// reading or deserializing files_json and attempts_json. Callers that need
// per-file progress or attempt logs should call TaskDetail(taskID).
func (m *Manager) ListTasksSummary() ([]Task, error) {
	return m.queryTaskSummaries(`SELECT` + taskSummarySelectColumns + `
		FROM download_tasks` + taskListOrderSQL)
}

// ListNonTerminalTasks returns only non-terminal tasks (excluding completed and
// canceled rows) without deserializing files_json or attempts_json.
func (m *Manager) ListNonTerminalTasks() ([]Task, error) {
	return m.queryTaskSummaries(`SELECT` + taskSummarySelectColumns + `
		FROM download_tasks
		WHERE status NOT IN ('completed', 'canceled')` + taskListOrderSQL)
}

// ListPartialTasksBySite returns all currently persisted partial tasks for
// siteID without deserializing files_json or attempts_json.
func (m *Manager) ListPartialTasksBySite(siteID site.ID) ([]Task, error) {
	if m == nil || m.db == nil {
		return nil, nil
	}
	sid := strings.ToLower(strings.TrimSpace(string(siteID)))
	if sid == "" {
		return nil, nil
	}
	return m.queryTaskSummaries(`SELECT`+taskSummarySelectColumns+`
		FROM download_tasks
		WHERE site = ? AND status = 'partial'`+taskListOrderSQL, sid)
}

// ListFailedOrPartialTasksBySite returns all currently persisted failed or
// partial tasks for siteID without deserializing files_json or attempts_json.
func (m *Manager) ListFailedOrPartialTasksBySite(siteID site.ID) ([]Task, error) {
	if m == nil || m.db == nil {
		return nil, nil
	}
	sid := strings.ToLower(strings.TrimSpace(string(siteID)))
	if sid == "" {
		return nil, nil
	}
	return m.queryTaskSummaries(`SELECT`+taskSummarySelectColumns+`
		FROM download_tasks
		WHERE site = ? AND status IN ('failed', 'partial')`+taskListOrderSQL, sid)
}

// RequeueSelfHealTask transitions one persisted non-running failed/partial task
// back to "queued" for automatic startup self-heal recovery. It deduplicates
// against any active/queued task for the same (site, kind, target_id, cid),
// normalizes source to "auto" (preserving "queue") so automatic quota/backoff
// guards always apply, prunes failed part files, and wakes the worker loop.
func (m *Manager) RequeueSelfHealTask(taskID string) (bool, error) {
	if m == nil || m.db == nil {
		return false, nil
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return false, nil
	}
	nowStr := m.nowUTC().Format(time.RFC3339)

	m.mu.Lock()
	if m.migrationBlocked {
		m.mu.Unlock()
		return false, errCacheMigrationBlocked
	}
	if _, running := m.activeRun[taskID]; running {
		m.mu.Unlock()
		return false, nil
	}
	row := m.db.QueryRow(`SELECT`+taskSelectColumns+`
		FROM download_tasks
		WHERE task_id = ? AND status IN ('failed', 'partial')
	`, taskID)
	t, err := scanTask(row)
	if err != nil {
		m.mu.Unlock()
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	if IsDegradedTask(t) || IsConflictTask(t) {
		m.mu.Unlock()
		return false, nil
	}
	if _, active, fErr := m.findActiveOrQueuedLocked(t.Site, t.Kind, t.TargetID, t.CID); fErr != nil {
		m.mu.Unlock()
		return false, fErr
	} else if active {
		m.mu.Unlock()
		return false, nil
	}

	prevTask := t
	prunedFiles, filesChanged := pruneTaskFilesForRetry(t)
	t.Files = prunedFiles
	recalculateTaskProgress(&t)
	source := strings.ToLower(strings.TrimSpace(t.Source))
	if source != "auto" && source != "queue" {
		source = "auto"
	}
	t.Source = source
	t.Status = "queued"
	t.PauseReason = ""
	t.ErrorKind = ""
	t.ErrorMessage = ""
	t.LastError = ""
	t.UpdatedAt = nowStr

	filesRaw, _ := json.Marshal(t.Files)
	res, err := m.db.Exec(`
		UPDATE download_tasks
		SET
			status = 'queued',
			source = ?,
			pause_reason = '',
			error_kind = '',
			error_message = '',
			files_json = ?,
			bytes_downloaded = ?,
			total_bytes = ?,
			progress = ?,
			updated_at = ?
		WHERE task_id = ? AND status IN ('failed', 'partial')
	`, t.Source, string(filesRaw), t.BytesDownloaded, t.TotalBytes, t.Progress, t.UpdatedAt, t.TaskID)
	if err != nil {
		m.mu.Unlock()
		return false, err
	}
	changed, _ := res.RowsAffected()
	if changed > 0 {
		if filesChanged {
			cleanPrunedTaskPartFiles(prevTask, prunedFiles)
		}
		delete(m.initialPlans, t.TaskID)
		m.clearTaskCachedMetadataLocked(t.TaskID)
		delete(m.manualProbeTasks, t.TaskID)
		delete(m.pendingPrunedCleanups, t.TaskID)
		m.clearTaskResolutionStateLocked(t.TaskID)
		m.taskFaults.Delete(t.TaskID)
		m.clearTaskOutcome(t.TaskID)
	}
	m.mu.Unlock()

	if changed > 0 {
		if refreshed, ok, gErr := m.GetTask(t.TaskID); gErr == nil && ok {
			m.emitUpdate(refreshed)
		}
		m.notifyTaskWaiters()
		m.notifyWake()
		return true, nil
	}
	return false, nil
}

// ResolveHealedPartialTask transitions one persisted non-running partial task
// to completed after startup self-heal has repaired its library item metadata.
// It strips failed cover placeholder rows, clears error fields, sets progress
// to 1.0, and optionally clears an off-allowlist cover_url without any schema change.
func (m *Manager) ResolveHealedPartialTask(taskID string, clearCoverURL bool) (bool, error) {
	if m == nil || m.db == nil {
		return false, nil
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return false, nil
	}
	nowStr := m.nowUTC().Format(time.RFC3339)

	m.mu.Lock()
	if _, running := m.activeRun[taskID]; running {
		m.mu.Unlock()
		return false, nil
	}
	row := m.db.QueryRow(`SELECT`+taskSelectColumns+`
		FROM download_tasks
		WHERE task_id = ? AND status = 'partial'
	`, taskID)
	t, err := scanTask(row)
	if err != nil {
		m.mu.Unlock()
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}

	if len(t.Files) > 0 {
		kept := make([]TaskFileProgress, 0, len(t.Files))
		for _, f := range t.Files {
			if f.Status == "failed" && (strings.EqualFold(strings.TrimSpace(f.Role), "cover") || strings.EqualFold(strings.TrimSpace(f.Path), "cover")) {
				continue
			}
			kept = append(kept, f)
		}
		t.Files = kept
	}
	sanitizeAndRecomputeTerminalTask(&t)
	if t.Files == nil {
		t.Files = []TaskFileProgress{}
	}
	t.Status = "completed"
	t.PauseReason = ""
	t.ErrorKind = ""
	t.ErrorMessage = ""
	t.LastError = ""
	t.Progress = 1.0
	if clearCoverURL {
		t.CoverURL = ""
	}
	t.UpdatedAt = nowStr

	filesJSON, _ := json.Marshal(t.Files)
	res, err := m.db.Exec(`
		UPDATE download_tasks
		SET
			status = 'completed',
			pause_reason = '',
			error_kind = '',
			error_message = '',
			cover_url = ?,
			bytes_downloaded = ?,
			total_bytes = ?,
			progress = ?,
			files_json = ?,
			updated_at = ?
		WHERE task_id = ? AND status = 'partial'
	`, t.CoverURL, t.BytesDownloaded, t.TotalBytes, t.Progress, string(filesJSON), t.UpdatedAt, t.TaskID)
	if err != nil {
		m.mu.Unlock()
		return false, err
	}
	changed, _ := res.RowsAffected()
	if changed > 0 {
		delete(m.initialPlans, t.TaskID)
		m.clearTaskCachedMetadataLocked(t.TaskID)
		delete(m.manualProbeTasks, t.TaskID)
		delete(m.pendingPrunedCleanups, t.TaskID)
		m.clearTaskResolutionStateLocked(t.TaskID)
		m.taskFaults.Delete(t.TaskID)
		m.clearTaskOutcome(t.TaskID)
	}
	m.mu.Unlock()

	return changed > 0, nil
}

func (m *Manager) queryTaskSummaries(query string, args ...any) ([]Task, error) {
	rows, err := m.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Task
	for rows.Next() {
		t, err := scanTaskSummary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m.withTaskFault(t))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i := range out {
		m.fillPartialReason(&out[i])
	}
	m.applyQueuedOrder(out)
	return out, nil
}

func (m *Manager) listTasksSummaryByIDs(ids []string) ([]Task, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	const chunkSize = 400
	byID := make(map[string]Task, len(ids))
	for start := 0; start < len(ids); start += chunkSize {
		end := min(start+chunkSize, len(ids))
		chunk := ids[start:end]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		batch, err := m.queryTaskSummaries(`SELECT`+taskSummarySelectColumns+`
			FROM download_tasks
			WHERE task_id IN (`+ph+`)`, args...)
		if err != nil {
			return nil, err
		}
		for _, t := range batch {
			byID[t.TaskID] = t
		}
	}
	out := make([]Task, 0, len(byID))
	for _, id := range ids {
		if t, ok := byID[id]; ok {
			out = append(out, t)
		}
	}
	return out, nil
}

// getTaskRowLocked reads a task row directly from SQLite without invoking
// fillPartialReason (which queries library.Store) or overlaying taskFaults.
// Caller must hold m.mu.
func (m *Manager) getTaskRowLocked(taskID string) (Task, bool, error) {
	row := m.db.QueryRow(`SELECT`+taskSelectColumns+`
		FROM download_tasks
		WHERE task_id = ?
	`, taskID)
	t, err := scanTask(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return Task{}, false, nil
		}
		return Task{}, false, err
	}
	return t, true, nil
}

// GetTask retrieves a single task by taskID.
func (m *Manager) GetTask(taskID string) (Task, bool, error) {
	row := m.db.QueryRow(`SELECT`+taskSelectColumns+`
		FROM download_tasks
		WHERE task_id = ?
	`, taskID)
	t, err := scanTask(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return Task{}, false, nil
		}
		return Task{}, false, err
	}
	t = m.withTaskFault(t)
	m.fillPartialReason(&t)
	return t, true, nil
}

// TaskDetail returns the task along with its per-file progress manifest and desensitized attempt log.
func (m *Manager) TaskDetail(taskID string) (TaskDetail, bool, error) {
	t, ok, err := m.GetTask(taskID)
	if err != nil || !ok {
		return TaskDetail{}, ok, err
	}
	return TaskDetail{
		Task:     t,
		Files:    t.Files,
		Attempts: t.Attempts,
	}, true, nil
}

func normalizeDownloadSite(raw string) site.ID {
	if sid, ok := site.ParseID(strings.TrimSpace(raw)); ok {
		return sid
	}
	return site.Bilibili
}

func (m *Manager) listQueuedIDsLocked() ([]string, error) {
	rows, err := m.db.Query(`SELECT task_id FROM download_tasks WHERE status = 'queued' ORDER BY rowid ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (m *Manager) effectiveQueuedOrderLocked(dbQueuedIDs []string) []string {
	if len(dbQueuedIDs) == 0 {
		m.queueOrder = nil
		return nil
	}
	queuedSet := make(map[string]bool, len(dbQueuedIDs))
	for _, id := range dbQueuedIDs {
		queuedSet[id] = true
	}
	out := make([]string, 0, len(dbQueuedIDs))
	seen := make(map[string]bool, len(dbQueuedIDs))
	for _, id := range m.queueOrder {
		if queuedSet[id] && !seen[id] {
			out = append(out, id)
			seen[id] = true
		}
	}
	for _, id := range dbQueuedIDs {
		if !seen[id] {
			out = append(out, id)
			seen[id] = true
		}
	}
	if len(m.queueOrder) > 0 {
		m.queueOrder = append([]string(nil), out...)
	}
	return out
}

func (m *Manager) removeQueueOrderLocked(taskID string) {
	if len(m.queueOrder) == 0 {
		return
	}
	dst := m.queueOrder[:0]
	for _, id := range m.queueOrder {
		if id != taskID {
			dst = append(dst, id)
		}
	}
	if len(dst) == 0 {
		m.queueOrder = nil
	} else {
		m.queueOrder = dst
	}
}

func (m *Manager) applyQueuedOrder(tasks []Task) {
	var queuedPos []int
	for i := range tasks {
		if tasks[i].Status == "queued" {
			queuedPos = append(queuedPos, i)
		}
	}
	if len(queuedPos) < 2 {
		return
	}
	m.mu.Lock()
	dbIDs, err := m.listQueuedIDsLocked()
	var order []string
	if err == nil && len(dbIDs) > 0 {
		order = m.effectiveQueuedOrderLocked(dbIDs)
	}
	m.mu.Unlock()
	if len(order) == 0 {
		return
	}
	rank := make(map[string]int, len(order))
	for i, id := range order {
		rank[id] = i
	}
	queued := make([]Task, len(queuedPos))
	for i, idx := range queuedPos {
		queued[i] = tasks[idx]
	}
	sort.SliceStable(queued, func(i, j int) bool {
		ri, oki := rank[queued[i].TaskID]
		rj, okj := rank[queued[j].TaskID]
		switch {
		case oki && okj:
			return ri < rj
		case oki:
			return true
		case okj:
			return false
		default:
			return false
		}
	})
	for i, idx := range queuedPos {
		tasks[idx] = queued[i]
	}
}

func (m *Manager) claimNextQueuedLocked() (Task, bool, bool, time.Time) {
	query := `SELECT` + taskSelectColumns + `
		FROM download_tasks
		WHERE status = 'queued'`
	var args []any
	if len(m.activeRun) > 0 {
		query += " AND task_id NOT IN (" + strings.TrimSuffix(strings.Repeat("?,", len(m.activeRun)), ",") + ")"
		for id := range m.activeRun {
			args = append(args, id)
		}
	}
	query += " ORDER BY rowid ASC"
	rows, err := m.db.Query(query, args...)
	if err != nil {
		return Task{}, false, false, time.Time{}
	}
	var candidates []Task
	for rows.Next() {
		t, sErr := scanTask(rows)
		if sErr != nil {
			_ = rows.Close()
			return Task{}, false, false, time.Time{}
		}
		candidates = append(candidates, t)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil || len(candidates) == 0 {
		if len(candidates) == 0 {
			m.queueOrder = nil
		}
		return Task{}, false, false, time.Time{}
	}

	// Reorder candidates by manual queue priority (pruning stale IDs).
	if len(m.queueOrder) > 0 {
		queuedIDs := make([]string, len(candidates))
		for i := range candidates {
			queuedIDs[i] = candidates[i].TaskID
		}
		order := m.effectiveQueuedOrderLocked(queuedIDs)
		rank := make(map[string]int, len(order))
		for i, id := range order {
			rank[id] = i
		}
		sort.SliceStable(candidates, func(i, j int) bool {
			return rank[candidates[i].TaskID] < rank[candidates[j].TaskID]
		})
	}

	// Skip sites currently in backoff for all non-probe tasks (including extra manual
	// tasks) so one site's risk-control backoff never blocks other healthy sites (DEC-088)
	// and never bursts concurrent probes (DEC-089). Explicit single-shot manual-probe
	// tasks bypass siteBackoffFn with at most 1 probe in flight per site.
	var (
		now             = time.Now().UTC()
		earliestSkipped time.Time
		eligible        = make([]Task, 0, len(candidates))
		backoffCache    map[site.ID]struct {
			blocked bool
			until   time.Time
		}
	)
	if m.siteBackoffFn != nil {
		backoffCache = make(map[site.ID]struct {
			blocked bool
			until   time.Time
		}, 4)
	}
	for _, c := range candidates {
		sid := normalizeDownloadSite(c.Site)
		if m.manualProbeTasks[c.TaskID] {
			if m.activeProbeSite[sid] != "" {
				continue
			}
			eligible = append(eligible, c)
			continue
		}
		if m.siteBackoffFn != nil {
			res, cached := backoffCache[sid]
			if !cached {
				inBackoff, until := m.siteBackoffFn(sid)
				res.blocked = inBackoff && until.After(now)
				res.until = until.UTC()
				backoffCache[sid] = res
			}
			if res.blocked {
				if earliestSkipped.IsZero() || res.until.Before(earliestSkipped) {
					earliestSkipped = res.until
				}
				continue
			}
		}
		eligible = append(eligible, c)
	}
	if len(eligible) == 0 {
		return Task{}, false, false, earliestSkipped
	}

	// Cross-site anti-starvation: prefer a site with the fewest currently active
	// download slots so one site's backlog never fills all concurrency slots and
	// starves other sites; tie-break by effective queue order (manual priority, then FIFO).
	activeBySite := make(map[site.ID]int, len(m.activeSite))
	for _, s := range m.activeSite {
		activeBySite[normalizeDownloadSite(s)]++
	}
	bestIdx := 0
	bestActive := activeBySite[normalizeDownloadSite(eligible[0].Site)]
	for i := 1; i < len(eligible); i++ {
		cnt := activeBySite[normalizeDownloadSite(eligible[i].Site)]
		if cnt < bestActive {
			bestActive = cnt
			bestIdx = i
			if bestActive == 0 {
				break
			}
		}
	}

	t := eligible[bestIdx]
	nowStr := now.Format(time.RFC3339)
	res, err := m.db.Exec(`
		UPDATE download_tasks
		SET status = 'running', pause_reason = '', error_kind = '', error_message = '', updated_at = ?
		WHERE task_id = ? AND status = 'queued'
	`, nowStr, t.TaskID)
	if err != nil {
		return Task{}, false, false, earliestSkipped
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Task{}, false, false, earliestSkipped
	}
	isManualProbe := m.manualProbeTasks[t.TaskID]
	if isManualProbe {
		delete(m.manualProbeTasks, t.TaskID)
		if m.activeProbeSite == nil {
			m.activeProbeSite = make(map[site.ID]string)
		}
		m.activeProbeSite[normalizeDownloadSite(t.Site)] = t.TaskID
	}
	m.removeQueueOrderLocked(t.TaskID)
	t.Status = "running"
	t.PauseReason = ""
	t.ErrorKind = ""
	t.ErrorMessage = ""
	t.UpdatedAt = nowStr
	return t, isManualProbe, true, earliestSkipped
}

func (m *Manager) resetFileProgress(t *Task, relPath string) {
	if t == nil {
		return
	}
	relID := taskFileIdentity(relPath)
	for i := range t.Files {
		if taskFileIdentity(t.Files[i].Path) == relID {
			t.Files[i].DownloadedBytes = 0
			t.Files[i].TotalBytes = 0
			t.Files[i].SpeedBps = 0
			if t.Files[i].Status == "downloading" || t.Files[i].Status == "verifying" {
				t.Files[i].Status = "waiting"
			}
		}
	}
	if t.ProgressOwner != nil {
		ownerRelID := taskFileIdentity(t.ProgressPrefix + relPath)
		for i := range t.ProgressOwner.Files {
			if taskFileIdentity(t.ProgressOwner.Files[i].Path) == ownerRelID {
				t.ProgressOwner.Files[i].DownloadedBytes = 0
				t.ProgressOwner.Files[i].TotalBytes = 0
				t.ProgressOwner.Files[i].SpeedBps = 0
				if t.ProgressOwner.Files[i].Status == "downloading" || t.ProgressOwner.Files[i].Status == "verifying" {
					t.ProgressOwner.Files[i].Status = "waiting"
				}
			}
		}
	}
	recalculateTaskProgress(t)
	if t.ProgressOwner != nil && isSwapStageDir(t.ItemDir) {
		t.ProgressOwner.BytesDownloaded = t.BytesDownloaded
		t.ProgressOwner.TotalBytes = t.TotalBytes
		t.ProgressOwner.Progress = t.Progress
	}
}

func (m *Manager) setFileProgress(t *Task, role, relPath, status string, downloaded, total, speed int64) {
	if t == nil {
		return
	}
	inStage := isSwapStageDir(t.ItemDir)
	relID := taskFileIdentity(relPath)
	found := false
	for i := range t.Files {
		if t.Files[i].Path == relPath || (inStage && taskFileIdentity(t.Files[i].Path) == relID) {
			t.Files[i].Path = relPath
			t.Files[i].Role = role
			t.Files[i].Status = status
			t.Files[i].DownloadedBytes = downloaded
			if total > 0 {
				t.Files[i].TotalBytes = total
			} else if status == "failed" {
				t.Files[i].TotalBytes = 0
			}
			t.Files[i].SpeedBps = speed
			if status == "completed" || status == "downloading" || status == "verifying" {
				t.Files[i].Error = ""
			}
			found = true
			break
		}
	}
	if !found {
		t.Files = append(t.Files, TaskFileProgress{
			Role:            role,
			Path:            relPath,
			Status:          status,
			DownloadedBytes: downloaded,
			TotalBytes:      total,
			SpeedBps:        speed,
		})
	}
	if status == "completed" && (downloaded > 0 || total > 0) {
		recalculateTaskProgress(t)
		if t.ProgressOwner != nil && inStage {
			t.ProgressOwner.BytesDownloaded = t.BytesDownloaded
			t.ProgressOwner.TotalBytes = t.TotalBytes
			t.ProgressOwner.Progress = t.Progress
		}
	}
}

func sanitizeTaskFileError(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	cleaned := library.SanitizeMissingRecords([]library.MissingRecord{{Reason: trimmed}})
	if len(cleaned) == 0 {
		return ""
	}
	return strings.TrimSpace(cleaned[0].Reason)
}

func (m *Manager) setFileError(t *Task, role, relPath, rawErr string) {
	if t == nil {
		return
	}
	cleanErr := sanitizeTaskFileError(rawErr)
	inStage := isSwapStageDir(t.ItemDir)
	relID := taskFileIdentity(relPath)
	found := false
	for i := range t.Files {
		if t.Files[i].Path == relPath || (inStage && taskFileIdentity(t.Files[i].Path) == relID) {
			t.Files[i].Path = relPath
			if role != "" {
				t.Files[i].Role = role
			}
			t.Files[i].Status = "failed"
			t.Files[i].DownloadedBytes = 0
			t.Files[i].TotalBytes = 0
			t.Files[i].SpeedBps = 0
			t.Files[i].Error = cleanErr
			found = true
			break
		}
	}
	if !found {
		t.Files = append(t.Files, TaskFileProgress{
			Role:   role,
			Path:   relPath,
			Status: "failed",
			Error:  cleanErr,
		})
	}
	recalculateTaskProgress(t)
	if t.ProgressOwner != nil && inStage {
		t.ProgressOwner.BytesDownloaded = t.BytesDownloaded
		t.ProgressOwner.TotalBytes = t.TotalBytes
		t.ProgressOwner.Progress = t.Progress
	}
}

func isStageSubpath(rel string) bool {
	return strings.Contains(filepath.ToSlash(rel), library.SwapStageDirPrefix)
}

func cleanLogicalTaskFilePath(rel string) string {
	p := filepath.ToSlash(strings.TrimSpace(rel))
	for strings.HasSuffix(p, storage.TempSuffix) {
		p = strings.TrimSuffix(p, storage.TempSuffix)
	}
	return p
}

func recalculateTaskProgress(t *Task) {
	if t == nil {
		return
	}
	var downloaded, total int64
	var activeDownloaded, activeTotal int64
	var completedFiles, activeFiles, failedFiles, waitingFiles int
	for _, f := range t.Files {
		if isSwapStageDir(f.ItemDir) || isStageSubpath(f.Path) {
			continue
		}
		if isTempStagingPath(f.Path) {
			if (f.Status == "downloading" || f.Status == "verifying") && (f.DownloadedBytes > 0 || f.TotalBytes > 0) {
				downloaded += f.DownloadedBytes
				ft := f.TotalBytes
				if ft < f.DownloadedBytes {
					ft = f.DownloadedBytes
				}
				total += ft
				activeDownloaded += f.DownloadedBytes
				activeTotal += ft
				activeFiles++
			}
			continue
		}
		if strings.HasSuffix(filepath.ToSlash(f.Path), storage.TempSuffix) && f.Status == "waiting" && f.DownloadedBytes == 0 && f.TotalBytes == 0 {
			continue
		}
		switch f.Status {
		case "completed":
			sz := f.DownloadedBytes
			if sz <= 0 {
				sz = f.TotalBytes
			}
			if sz > 0 {
				downloaded += sz
				total += sz
			}
			completedFiles++
		case "downloading", "verifying":
			if f.DownloadedBytes > 0 || f.TotalBytes > 0 {
				downloaded += f.DownloadedBytes
				ft := f.TotalBytes
				if ft < f.DownloadedBytes {
					ft = f.DownloadedBytes
				}
				total += ft
				activeDownloaded += f.DownloadedBytes
				activeTotal += ft
			}
			activeFiles++
		case "failed":
			failedFiles++
		case "waiting":
			waitingFiles++
		}
	}
	t.BytesDownloaded = downloaded
	t.TotalBytes = total
	totalCounted := completedFiles + activeFiles + failedFiles + waitingFiles
	switch {
	case totalCounted == 0 && total == 0:
		t.Progress = 0
	case failedFiles > 0 && completedFiles == 0 && activeFiles == 0:
		t.Progress = 0
	case total > 0:
		p := float64(downloaded) / float64(total)
		if totalCounted > 0 && (failedFiles > 0 || waitingFiles > 0) {
			var fileFrac float64
			if activeFiles == 0 {
				fileFrac = float64(completedFiles) / float64(totalCounted)
			} else {
				activeFrac := 0.0
				if activeTotal > 0 {
					activeFrac = float64(activeDownloaded) / float64(activeTotal)
				}
				fileFrac = (float64(completedFiles) + float64(activeFiles)*activeFrac) / float64(totalCounted)
			}
			if p > fileFrac {
				p = fileFrac
			}
		}
		if p > 0.99 && (activeFiles > 0 || failedFiles > 0 || waitingFiles > 0) {
			p = 0.99
		}
		if p < 0 {
			p = 0
		}
		if p > 1.0 {
			p = 1.0
		}
		t.Progress = p
	case completedFiles > 0 && totalCounted > 0:
		p := float64(completedFiles) / float64(totalCounted)
		if p > 0.99 && (activeFiles > 0 || failedFiles > 0 || waitingFiles > 0) {
			p = 0.99
		}
		t.Progress = p
	default:
		t.Progress = 0
	}
}

func isPauseOrStopDownloadError(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if err == nil {
		return false
	}
	var netPause *networkPauseError
	if errors.As(err, &netPause) {
		return true
	}
	if isSiteStopError(err) {
		return true
	}
	k := classifyDownloadError(err)
	return k == site.ErrKindQuota || k == site.ErrKindBackoff
}

// markVideoDownloadInterrupted updates video file progress after a download
// interruption: pause/stop errors preserve the file's own byte checkpoint
// without clobbering it to "failed" or copying task-level cover bytes, while
// real failures record a sanitized per-file error.
func (m *Manager) markVideoDownloadInterrupted(ctx context.Context, t *Task, role, relPath string, err error) {
	if t == nil || err == nil {
		return
	}
	if isPauseOrStopDownloadError(ctx, err) {
		relID := taskFileIdentity(relPath)
		for i := range t.Files {
			fid := taskFileIdentity(t.Files[i].Path)
			if fid == relID || trimStagingSuffixes(t.Files[i].Path) == relID {
				t.Files[i].SpeedBps = 0
			}
		}
		return
	}
	m.setFileError(t, role, relPath, err.Error())
}

// stripLinkedTaskProgressPrefix strips a child task's ProgressPrefix
// ("videos/<bvid>/") from a slash-normalized relative path when the file entry
// carries its own ItemDir. Genuine subdirectories (e.g. "images/01.jpg") and
// traversal segments (".", "..") are never stripped.
func stripLinkedTaskProgressPrefix(rel string) (prefix, stripped string) {
	if !strings.HasPrefix(rel, "videos/") {
		return "", rel
	}
	rest := strings.TrimPrefix(rel, "videos/")
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash+1 >= len(rest) {
		return "", rel
	}
	seg := rest[:slash]
	if seg == "." || seg == ".." {
		return "", rel
	}
	return rel[:len("videos/")+slash+1], rest[slash+1:]
}

func taskFileDiskRootAndRel(itemDir string, f TaskFileProgress) (root, rel, prefix string) {
	root = strings.TrimSpace(itemDir)
	rel = filepath.ToSlash(strings.TrimSpace(f.Path))
	if fDir := strings.TrimSpace(f.ItemDir); fDir != "" {
		root = fDir
		prefix, rel = stripLinkedTaskProgressPrefix(rel)
	}
	return root, rel, prefix
}

func taskExactFileExistsOnDisk(itemDir string, f TaskFileProgress) bool {
	root, rel, _ := taskFileDiskRootAndRel(itemDir, f)
	if root == "" || isSwapStageDir(root) {
		return false
	}
	if rel == "" || isStageSubpath(rel) {
		return false
	}
	full, err := library.ResolveItemPath(root, rel)
	if err != nil {
		return false
	}
	info, sErr := os.Lstat(full)
	return sErr == nil && !info.IsDir()
}

func taskFileExistsOnDisk(itemDir string, f TaskFileProgress) bool {
	root, rel, _ := taskFileDiskRootAndRel(itemDir, f)
	if root == "" || isSwapStageDir(root) {
		return false
	}
	if rel == "" || isStageSubpath(rel) {
		return false
	}
	candidates := []string{rel}
	if !strings.HasSuffix(rel, storage.TempSuffix+storage.TempSuffix) {
		candidates = append(candidates, rel+storage.TempSuffix)
	}
	if !isTempStagingPath(rel) && !strings.HasSuffix(rel, storage.TempSuffix) && taskFileOwned(f) {
		candidates = append(candidates,
			rel+stageSuffix,
			rel+stageSuffix+storage.TempSuffix,
			rel+origSuffix,
			rel+origSuffix+storage.TempSuffix,
		)
	}
	for _, cand := range candidates {
		full, err := library.ResolveItemPath(root, cand)
		if err != nil {
			continue
		}
		if info, sErr := os.Lstat(full); sErr == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

// syncStageSubtaskToOwner copies attempts and clean logical file progress/errors
// from a temporary .trace-stage-* subtask back onto owner without leaking dead
// stage directory paths or temporary .part entries.
func syncStageSubtaskToOwner(owner, stageSub *Task, runErr error) {
	if owner == nil || stageSub == nil {
		return
	}
	owner.Attempts = stageSub.Attempts

	// Drop any stale .trace-stage-* or temp staging entries previously accumulated on owner.
	cleanedOwner := make([]TaskFileProgress, 0, len(owner.Files))
	for _, f := range owner.Files {
		if isSwapStageDir(f.ItemDir) || isStageSubpath(f.Path) || isTempStagingPath(f.Path) {
			continue
		}
		if strings.HasSuffix(filepath.ToSlash(f.Path), storage.TempSuffix) && !taskFileExistsOnDisk(owner.ItemDir, f) {
			continue
		}
		cleanedOwner = append(cleanedOwner, f)
	}
	owner.Files = cleanedOwner

	fallbackErr := ""
	if runErr != nil {
		fallbackErr = sanitizeTaskFileError(runErr.Error())
	}

	for _, f := range stageSub.Files {
		if isTempStagingPath(f.Path) || isStageSubpath(f.Path) {
			continue
		}
		logicalPath := cleanLogicalTaskFilePath(f.Path)
		if logicalPath == "" {
			continue
		}
		if f.Status == "waiting" && f.DownloadedBytes == 0 && f.TotalBytes == 0 && strings.TrimSpace(f.Error) == "" {
			continue
		}
		cp := f
		cp.Path = logicalPath
		cp.ItemDir = ""
		cp.Owned = false
		cp.Error = sanitizeTaskFileError(cp.Error)
		if runErr != nil && (cp.Status == "downloading" || cp.Status == "verifying") {
			cp.Status = "failed"
			cp.DownloadedBytes = 0
			cp.TotalBytes = 0
			cp.SpeedBps = 0
			if cp.Error == "" {
				cp.Error = fallbackErr
			}
		}
		if cp.Status == "failed" {
			cp.DownloadedBytes = 0
			cp.TotalBytes = 0
			cp.SpeedBps = 0
		}
		merged := false
		for i := range owner.Files {
			if taskFileIdentity(owner.Files[i].Path) == taskFileIdentity(cp.Path) {
				owner.Files[i] = cp
				merged = true
				break
			}
		}
		if !merged {
			owner.Files = append(owner.Files, cp)
		}
	}
	recalculateTaskProgress(owner)
}

// pruneTaskFilesForRetry removes stale .trace-stage-*, orphaned .part/temp rows,
// and dead downloading/waiting ghost rows from t.Files when resuming or retrying a
// task, while preserving valid completed rows and owned resumable .part checkpoints
// that still exist on disk.
func pruneTaskFilesForRetry(t Task) ([]TaskFileProgress, bool) {
	if len(t.Files) == 0 {
		return nil, false
	}
	isFailedOrPartial := t.Status == "failed" || t.Status == "partial"
	out := make([]TaskFileProgress, 0, len(t.Files))
	changed := false
	for _, f := range t.Files {
		if isSwapStageDir(f.ItemDir) || isStageSubpath(f.Path) {
			changed = true
			continue
		}
		onDisk := taskFileExistsOnDisk(t.ItemDir, f)
		if isTempStagingPath(f.Path) {
			if (!isFailedOrPartial || f.Status != "failed") && onDisk && taskFileOwned(f) {
				if !f.Owned || f.Status != "waiting" || f.SpeedBps != 0 || f.Error != "" {
					f.Owned = true
					f.Status = "waiting"
					f.SpeedBps = 0
					f.Error = ""
					changed = true
				}
				out = append(out, f)
			} else {
				changed = true
			}
			continue
		}
		if strings.HasSuffix(filepath.ToSlash(f.Path), storage.TempSuffix) && !onDisk {
			changed = true
			continue
		}
		if (f.Status == "waiting" || f.Status == "downloading" || f.Status == "verifying") && (isFailedOrPartial || !onDisk) {
			if onDisk && taskFileOwned(f) {
				f.Owned = true
				f.Status = "waiting"
				f.SpeedBps = 0
				f.Error = ""
				changed = true
				out = append(out, f)
			} else {
				changed = true
			}
			continue
		}
		if f.Status == "failed" {
			if onDisk && taskFileOwned(f) {
				f.Owned = true
				f.Status = "waiting"
				f.SpeedBps = 0
				f.Error = ""
				if !taskExactFileExistsOnDisk(t.ItemDir, f) {
					f.DownloadedBytes = 0
					f.TotalBytes = 0
				}
				changed = true
				out = append(out, f)
				continue
			}
			if isFailedOrPartial && !onDisk {
				changed = true
				continue
			}
			if f.Error != "" {
				f.Error = ""
				changed = true
			}
		}
		out = append(out, f)
	}
	return out, changed
}

// sanitizeAndRecomputeTerminalTask removes dead staging rows from a terminal
// task (failed, partial, completed) while keeping any owned on-disk temp files
// needed by cleanTaskPartFiles/claimTaskFile, then recalculates task-level
// bytes and progress.
func sanitizeAndRecomputeTerminalTask(t *Task) {
	if t == nil {
		return
	}
	if len(t.Files) > 0 {
		filtered := make([]TaskFileProgress, 0, len(t.Files))
		for _, f := range t.Files {
			if isSwapStageDir(f.ItemDir) || isStageSubpath(f.Path) {
				continue
			}
			if isTempStagingPath(f.Path) {
				if !taskFileExistsOnDisk(t.ItemDir, f) {
					continue
				}
				if f.Status == "downloading" || f.Status == "verifying" {
					f.Status = "waiting"
					f.SpeedBps = 0
				}
			}
			if strings.HasSuffix(filepath.ToSlash(f.Path), storage.TempSuffix) && !taskFileExistsOnDisk(t.ItemDir, f) {
				continue
			}
			if (f.Status == "waiting" || f.Status == "downloading" || f.Status == "verifying") && !taskFileExistsOnDisk(t.ItemDir, f) {
				continue
			}
			if f.Error != "" {
				f.Error = sanitizeTaskFileError(f.Error)
			}
			filtered = append(filtered, f)
		}
		t.Files = filtered
	}
	recalculateTaskProgress(t)
}

func (m *Manager) recordAttempt(t *Task, relFile string, offset int64, rawURL string, attempt int, errKind string, httpStatus int) {
	m.recordAttemptHost(t, relFile, offset, rawURL, "", attempt, errKind, httpStatus)
}

func (m *Manager) recordAttemptHost(t *Task, relFile string, offset int64, rawURL, finalHost string, attempt int, errKind string, httpStatus int) {
	host := strings.TrimSpace(finalHost)
	if host != "" {
		if u, err := url.Parse(host); err == nil && u.Hostname() != "" {
			host = u.Hostname()
		} else if u, err := url.Parse("https://" + host); err == nil && u.Hostname() != "" {
			host = u.Hostname()
		} else {
			host = ""
		}
	}
	if host == "" {
		if u, err := url.Parse(rawURL); err == nil {
			host = u.Hostname()
		}
	}
	entry := TaskAttempt{
		Time:       time.Now().UTC().Format(time.RFC3339),
		File:       relFile,
		Offset:     offset,
		Host:       host,
		Attempt:    attempt,
		ErrorKind:  errKind,
		HTTPStatus: httpStatus,
	}
	t.Attempts = append(t.Attempts, entry)
	if len(t.Attempts) > 200 {
		t.Attempts = t.Attempts[len(t.Attempts)-200:]
	}
	ownerID := t.TaskID
	if ownerID == "" && t.ProgressOwner != nil {
		ownerID = t.ProgressOwner.TaskID
		t.ProgressOwner.Attempts = t.Attempts
	}
	if ownerID != "" && m.db != nil {
		_, _ = m.db.Exec(`
			INSERT INTO task_attempts (task_id, attempt_time, file_path, offset_bytes, host, attempt_num, error_kind, http_status)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, ownerID, entry.Time, entry.File, entry.Offset, entry.Host, entry.Attempt, entry.ErrorKind, entry.HTTPStatus)
	}
}

func (m *Manager) saveTaskProgress(t Task) error {
	return m.saveTaskProgressMode(t, false)
}

// saveRunningTaskProgress persists in-flight progress (such as file ownership
// claims or intermediate manifest/extra saves) while forcing the persisted
// SQLite status to stay "running". This prevents an in-memory status update
// (e.g. a premature "partial") from flipping download_tasks to a terminal state
// before runTask runs its final sanitize-and-commit update.
func (m *Manager) saveRunningTaskProgress(t Task) error {
	return m.saveTaskProgressMode(t, true)
}

func (m *Manager) saveTaskProgressMode(t Task, keepRunning bool) error {
	if m == nil || m.db == nil {
		return nil
	}
	if strings.TrimSpace(t.TaskID) == "" && t.ProgressOwner == nil {
		return nil
	}
	if t.ProgressOwner != nil {
		owner := t.ProgressOwner
		stagedSub := isSwapStageDir(t.ItemDir)
		if stagedSub {
			cleaned := owner.Files[:0]
			for _, f := range owner.Files {
				if !isSwapStageDir(f.ItemDir) && !isStageSubpath(f.Path) {
					cleaned = append(cleaned, f)
				}
			}
			owner.Files = cleaned
		}
		for _, file := range t.Files {
			if stagedSub {
				if isTempStagingPath(file.Path) || isStageSubpath(file.Path) {
					continue
				}
				if strings.HasSuffix(filepath.ToSlash(file.Path), storage.TempSuffix) && file.Status == "waiting" && file.DownloadedBytes == 0 && file.TotalBytes == 0 && strings.TrimSpace(file.Error) == "" {
					continue
				}
				file.Path = t.ProgressPrefix + cleanLogicalTaskFilePath(file.Path)
				file.ItemDir = ""
				file.Owned = false
			} else {
				file.Path = t.ProgressPrefix + file.Path
				file.ItemDir = t.ItemDir
			}
			file.Error = sanitizeTaskFileError(file.Error)
			found := false
			for i := range owner.Files {
				if owner.Files[i].Path == file.Path || (stagedSub && taskFileIdentity(owner.Files[i].Path) == taskFileIdentity(file.Path)) {
					owner.Files[i], found = file, true
					break
				}
			}
			if !found {
				owner.Files = append(owner.Files, file)
			}
		}
		if stagedSub {
			owner.BytesDownloaded = t.BytesDownloaded
			owner.TotalBytes = t.TotalBytes
			owner.Progress = t.Progress
		} else if t.BytesDownloaded > 0 || t.TotalBytes > 0 {
			owner.BytesDownloaded = t.BytesDownloaded
			owner.TotalBytes = t.TotalBytes
			owner.Progress = t.Progress
		}
		owner.Attempts = t.Attempts
		return m.saveTaskProgressMode(*owner, keepRunning)
	}
	if keepRunning {
		t.Status = "running"
		t.PauseReason = ""
		t.ErrorKind = ""
		t.ErrorMessage = ""
		t.LastError = ""
	}
	now := time.Now().UTC().Format(time.RFC3339)
	t.UpdatedAt = now
	if t.ErrorMessage == "" && t.LastError != "" {
		t.ErrorMessage = t.LastError
	}
	t.LastError = t.ErrorMessage
	filesJSON, _ := json.Marshal(t.Files)
	attemptsJSON, _ := json.Marshal(t.Attempts)
	res, err := m.db.Exec(`
		UPDATE download_tasks
		SET
			cid = ?, page = ?, title = ?, part_title = ?,
			mid = ?, author_uid = ?, author_name = ?, author_face = ?, cover_url = ?,
			status = ?, pause_reason = ?, error_kind = ?, error_message = ?, quality_hint = ?,
			bytes_downloaded = ?, total_bytes = ?, progress = ?,
			item_key = ?, item_dir = ?, files_json = ?, attempts_json = ?, updated_at = ?
		WHERE task_id = ? AND status = 'running'
	`,
		t.CID, t.Page, t.Title, t.PartTitle,
		t.Mid, t.AuthorUID, t.AuthorName, t.AuthorFace, t.CoverURL,
		t.Status, t.PauseReason, t.ErrorKind, t.ErrorMessage, t.QualityHint,
		t.BytesDownloaded, t.TotalBytes, t.Progress,
		t.ItemKey, t.ItemDir, string(filesJSON), string(attemptsJSON), t.UpdatedAt,
		t.TaskID,
	)
	if err != nil {
		return err
	}
	if changed, _ := res.RowsAffected(); changed == 0 {
		return nil
	}
	m.taskFaults.Delete(t.TaskID)
	m.emitUpdate(t)
	return nil
}

func (m *Manager) emitUpdate(t Task) {
	if t.ErrorMessage == "" && t.LastError != "" {
		t.ErrorMessage = t.LastError
	}
	t.LastError = t.ErrorMessage
	if t.TaskID == "" {
		return
	}
	m.notifyMu.Lock()
	cb := m.onTaskUpdate
	if cb == nil {
		m.notifyMu.Unlock()
		return
	}
	if m.lastNotify == nil {
		m.lastNotify = make(map[string]taskNotification)
	}
	previous := m.lastNotify[t.TaskID]
	if previous.status == t.Status && t.Status == "running" && time.Since(previous.at) < time.Second {
		m.notifyMu.Unlock()
		return
	}
	switch t.Status {
	case "completed", "failed", "canceled", "partial":
		delete(m.lastNotify, t.TaskID)
	default:
		m.lastNotify[t.TaskID] = taskNotification{status: t.Status, at: time.Now()}
	}
	m.notifyMu.Unlock()
	cb(t)
}

type taskNotification struct {
	status string
	at     time.Time
}

func (m *Manager) persistTaskProgress(task Task) {
	if err := m.saveTaskProgress(task); err != nil {
		task.Status, task.ErrorKind, task.ErrorMessage = "failed", "storage", "任务状态写入失败，请检查存储后重试"
		m.taskFaults.Store(task.TaskID, task)
		m.emitUpdate(task)
	}
}

func (m *Manager) withTaskFault(task Task) Task {
	if fault, exists := m.taskFaults.Load(task.TaskID); exists {
		return fault.(Task)
	}
	return task
}

// fillPartialReason backfills the concise missing-item summary on partial tasks
// whose persisted error_message was left empty (for example, items recorded
// before partial reasons were preserved on download_tasks). Must only be called
// when no active rows cursor holds the single SQLite connection.
func (m *Manager) fillPartialReason(task *Task) {
	if task == nil || task.Status != "partial" || m.lib == nil {
		return
	}
	if strings.TrimSpace(task.ErrorMessage) != "" || strings.TrimSpace(task.LastError) != "" || strings.TrimSpace(task.ItemKey) == "" {
		return
	}
	if meta, ok, err := m.lib.GetItemMetaOnly(task.ItemKey); err == nil && ok && len(meta.Missing) > 0 {
		task.ErrorMessage = summarizeMissingReasons(meta.Missing)
		task.LastError = task.ErrorMessage
	}
}

// siblingTaskFileOwnedError indicates that an existing target file or .part on
// disk is already registered by another non-terminal (queued/running/paused)
// download_tasks row rather than being an untracked foreign user file.
type siblingTaskFileOwnedError struct {
	TaskID string
	Status string
	Path   string
}

func (e *siblingTaskFileOwnedError) Error() string {
	status := strings.TrimSpace(e.Status)
	if status == "" {
		return "目标文件已由另一未结束任务登记，已保留其断点文件"
	}
	return "目标文件已由另一未结束任务 (" + status + ") 登记，已保留其断点文件"
}

func isSiblingTaskFileOwnedError(err error) bool {
	var sibErr *siblingTaskFileOwnedError
	return errors.As(err, &sibErr)
}

func taskOwnerID(t *Task) string {
	if t == nil {
		return ""
	}
	if id := strings.TrimSpace(t.TaskID); id != "" {
		return id
	}
	if t.ProgressOwner != nil {
		return strings.TrimSpace(t.ProgressOwner.TaskID)
	}
	return ""
}

// findSiblingNonTerminalVideoTask reports whether another non-terminal
// (queued/running/paused) download_tasks row already owns the Bilibili video
// (bvid, cid) — either as a standalone video/upgrade/supplement task or as
// another dynamic task that already registered owned files for this video.
func (m *Manager) findSiblingNonTerminalVideoTask(excludeTaskID, bvid string, cid int64) (Task, bool, error) {
	if m == nil || m.db == nil {
		return Task{}, false, nil
	}
	bvid = strings.TrimSpace(bvid)
	if bvid == "" {
		return Task{}, false, nil
	}
	excludeTaskID = strings.TrimSpace(excludeTaskID)
	videoItemKey := library.CanonicalItemKey("bilibili", "video", bvid)
	linkedPrefix := "videos/" + bvid + "/"

	rows, err := m.db.Query(`SELECT` + taskSelectColumns + `
		FROM download_tasks
		WHERE (site = 'bilibili' OR site = '') AND status IN ('queued', 'running', 'paused')
	`)
	if err != nil {
		return Task{}, false, err
	}
	defer rows.Close()

	for rows.Next() {
		sib, sErr := scanTask(rows)
		if sErr != nil {
			return Task{}, false, sErr
		}
		if excludeTaskID != "" && sib.TaskID == excludeTaskID {
			continue
		}
		switch sib.Kind {
		case "video":
			if (sib.TargetID == bvid || sib.ItemKey == videoItemKey) && (cid <= 0 || sib.CID <= 0 || sib.CID == cid) {
				return sib, true, nil
			}
		case "upgrade", "supplement":
			if sib.TargetID == bvid || sib.ItemKey == videoItemKey {
				return sib, true, nil
			}
		case "dynamic":
			for _, f := range sib.Files {
				if !taskFileOwned(f) {
					continue
				}
				if strings.HasPrefix(filepath.ToSlash(f.Path), linkedPrefix) {
					return sib, true, nil
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return Task{}, false, err
	}
	return Task{}, false, nil
}

func (m *Manager) findSiblingTaskOwningFile(t *Task, root, rel, baseRel string) (Task, bool, error) {
	if m == nil || m.db == nil || strings.TrimSpace(root) == "" {
		return Task{}, false, nil
	}
	selfID := ""
	ownerID := ""
	if t != nil {
		selfID = strings.TrimSpace(t.TaskID)
		if t.ProgressOwner != nil {
			ownerID = strings.TrimSpace(t.ProgressOwner.TaskID)
		}
	}
	rows, err := m.db.Query(`SELECT` + taskSelectColumns + `
		FROM download_tasks
		WHERE status IN ('queued', 'running', 'paused')
	`)
	if err != nil {
		return Task{}, false, err
	}
	defer rows.Close()

	for rows.Next() {
		sib, sErr := scanTask(rows)
		if sErr != nil {
			return Task{}, false, sErr
		}
		if (selfID != "" && sib.TaskID == selfID) || (ownerID != "" && sib.TaskID == ownerID) {
			continue
		}
		if siblingTaskOwnsFile(sib, root, rel, baseRel) {
			return sib, true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return Task{}, false, err
	}
	return Task{}, false, nil
}

func siblingTaskOwnsFile(sibling Task, root, rel, baseRel string) bool {
	relID := taskFileIdentity(rel)
	baseID := ""
	if baseRel != "" {
		baseID = taskFileIdentity(baseRel)
	}
	matches := func(p string) bool {
		id := taskFileIdentity(p)
		return id == relID || (baseID != "" && id == baseID)
	}
	sameSibRoot := sibling.ItemDir != "" && sameTaskDir(sibling.ItemDir, root)
	linkedPrefix := ""
	if base := filepath.Base(filepath.Clean(root)); base != "" && base != "." && base != string(filepath.Separator) {
		linkedPrefix = "videos/" + base + "/"
	}
	for _, file := range sibling.Files {
		if !taskFileOwned(file) {
			continue
		}
		fileRoot := sibling.ItemDir
		if file.ItemDir != "" {
			fileRoot = file.ItemDir
		}
		if fileRoot == "" || !sameTaskDir(fileRoot, root) {
			continue
		}
		if !sameSibRoot && file.ItemDir == "" {
			continue
		}
		if matches(file.Path) {
			return true
		}
		if file.ItemDir != "" {
			fp := filepath.ToSlash(file.Path)
			if linkedPrefix != "" && strings.HasPrefix(fp, linkedPrefix) && matches(strings.TrimPrefix(fp, linkedPrefix)) {
				return true
			}
			if _, stripped := stripLinkedTaskProgressPrefix(fp); stripped != fp && matches(stripped) {
				return true
			}
		}
	}
	return false
}

// Register task ownership before creating any file. A pre-existing name with
// no task checkpoint or manifest is a user file, and must never be replaced.
func (m *Manager) claimTaskFile(t *Task, root, rel, finalPath string) error {
	relID := taskFileIdentity(rel)
	baseRel := ""
	baseID := ""
	if isTempStagingPath(rel) {
		if trimmed := trimStagingSuffixes(rel); trimmed != "" && trimmed != rel {
			baseRel = trimmed
			baseID = taskFileIdentity(trimmed)
		}
	}
	matchesRelOrOwnedBase := func(existingPath string) bool {
		id := taskFileIdentity(existingPath)
		return id == relID || (baseID != "" && id == baseID)
	}

	owned := false
	sameTaskRoot := t.ItemDir == "" || sameTaskDir(t.ItemDir, root)
	for _, file := range t.Files {
		fileRoot := t.ItemDir
		if file.ItemDir != "" {
			fileRoot = file.ItemDir
		}
		if fileRoot != "" && !sameTaskDir(fileRoot, root) {
			continue
		}
		if !sameTaskRoot && file.ItemDir == "" {
			continue
		}
		if matchesRelOrOwnedBase(file.Path) && taskFileOwned(file) {
			owned = true
		}
	}
	if t.ProgressOwner != nil {
		ownerRelID := taskFileIdentity(t.ProgressPrefix + rel)
		ownerBaseID := ""
		if baseRel != "" {
			ownerBaseID = taskFileIdentity(t.ProgressPrefix + baseRel)
		}
		for _, file := range t.ProgressOwner.Files {
			fileRoot := t.ProgressOwner.ItemDir
			if file.ItemDir != "" {
				fileRoot = file.ItemDir
			}
			id := taskFileIdentity(file.Path)
			if (id == ownerRelID || (ownerBaseID != "" && id == ownerBaseID)) && sameTaskDir(fileRoot, root) && taskFileOwned(file) {
				owned = true
			}
		}
	}
	if m.lib != nil {
		if meta, ok, err := m.lib.GetItem(t.ItemKey); err != nil {
			return err
		} else if ok && sameTaskDir(meta.ItemDir, root) {
			for _, file := range meta.Media {
				if matchesRelOrOwnedBase(file.Path) {
					owned = true
				}
			}
		}
	}
	if !owned {
		for _, p := range []string{finalPath, finalPath + ".part"} {
			if _, err := os.Lstat(p); err == nil {
				if sib, ok, sErr := m.findSiblingTaskOwningFile(t, root, rel, baseRel); sErr != nil {
					return sErr
				} else if ok {
					return &siblingTaskFileOwnedError{
						TaskID: sib.TaskID,
						Status: sib.Status,
						Path:   rel,
					}
				}
				return &site.Error{
					Site:    normalizeDownloadSite(t.Site),
					Kind:    site.ErrKindStorage,
					Message: "目标文件已存在且未由本任务登记，已保留原文件",
				}
			} else if !os.IsNotExist(err) {
				return err
			}
		}
	}
	found := false
	for i := range t.Files {
		if taskFileIdentity(t.Files[i].Path) == relID {
			t.Files[i].Owned = true
			found = true
		}
	}
	if !found {
		t.Files = append(t.Files, TaskFileProgress{Path: rel, Status: "waiting", Owned: true})
	}
	return m.saveRunningTaskProgress(*t)
}

func taskFileIdentity(rel string) string {
	return strings.TrimSuffix(filepath.ToSlash(rel), ".part")
}

func taskFileOwned(file TaskFileProgress) bool {
	// Pre-ownership task records can prove a written file through a durable
	// length checkpoint or hash. A waiting filename alone grants no ownership.
	return file.Owned || file.SHA256 != "" || file.DownloadedBytes > 0 && file.TotalBytes >= file.DownloadedBytes
}

func taskRelativePath(task *Task, filePath string) string {
	if task.ItemDir != "" {
		if rel, err := filepath.Rel(task.ItemDir, filePath); err == nil {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.Base(filePath)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func viaJSON(v *library.ItemVia) string {
	if v == nil {
		return ""
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

func scanTask(r rowScanner) (Task, error) {
	var t Task
	var linkedInt int
	var filesRaw, attemptsRaw, viaRaw string
	err := r.Scan(
		&t.TaskID, &t.Site, &t.Kind, &t.Source, &t.TargetID, &t.CID, &t.Page, &t.Title, &t.PartTitle,
		&t.Mid, &t.AuthorUID, &t.AuthorName, &t.AuthorFace, &t.CoverURL, &linkedInt,
		&t.Status, &t.PauseReason, &t.ErrorKind, &t.ErrorMessage, &t.QualityHint,
		&t.BytesDownloaded, &t.TotalBytes, &t.Progress, &t.ItemKey, &t.ItemDir,
		&filesRaw, &attemptsRaw, &t.CreatedAt, &t.UpdatedAt, &viaRaw,
	)
	if viaRaw != "" {
		var via library.ItemVia
		if json.Unmarshal([]byte(viaRaw), &via) == nil && via.UID != "" {
			t.Via = &via
		}
	}
	t.LastError = t.ErrorMessage
	t.CacheLinkedVideos = linkedInt == 1
	if filesRaw != "" {
		_ = json.Unmarshal([]byte(filesRaw), &t.Files)
	}
	if attemptsRaw != "" {
		_ = json.Unmarshal([]byte(attemptsRaw), &t.Attempts)
	}
	return t, err
}

func scanTaskSummary(r rowScanner) (Task, error) {
	var t Task
	var linkedInt int
	var viaRaw string
	err := r.Scan(
		&t.TaskID, &t.Site, &t.Kind, &t.Source, &t.TargetID, &t.CID, &t.Page, &t.Title, &t.PartTitle,
		&t.Mid, &t.AuthorUID, &t.AuthorName, &t.AuthorFace, &t.CoverURL, &linkedInt,
		&t.Status, &t.PauseReason, &t.ErrorKind, &t.ErrorMessage, &t.QualityHint,
		&t.BytesDownloaded, &t.TotalBytes, &t.Progress, &t.ItemKey, &t.ItemDir,
		&t.CreatedAt, &t.UpdatedAt, &viaRaw,
	)
	if viaRaw != "" {
		var via library.ItemVia
		if json.Unmarshal([]byte(viaRaw), &via) == nil && via.UID != "" {
			t.Via = &via
		}
	}
	t.LastError = t.ErrorMessage
	t.CacheLinkedVideos = linkedInt == 1
	return t, err
}

func hashFileSHA256(filePath string) (string, int64, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func isTempStagingPath(rel string) bool {
	if strings.HasPrefix(path.Base(filepath.ToSlash(rel)), storage.TempPrefix) {
		return true
	}
	for _, marker := range stagingMarkers {
		if strings.HasSuffix(rel, marker) || strings.HasSuffix(rel, marker+".part") {
			return true
		}
	}
	return false
}

func cleanTaskPartFiles(t Task) {
	cleanTaskPartFilesExcluding(t, nil)
}

func cleanPrunedTaskPartFiles(before Task, kept []TaskFileProgress) {
	if len(before.Files) == 0 {
		return
	}
	keptIdentities := make(map[string]bool, len(kept))
	for _, f := range kept {
		keptIdentities[taskFileIdentity(f.Path)] = true
	}
	cleanTaskPartFilesExcluding(before, keptIdentities)
}

func cleanTaskPartFilesExcluding(t Task, excludeIdentities map[string]bool) {
	if len(t.Files) == 0 {
		return
	}
	for _, file := range t.Files {
		if len(excludeIdentities) > 0 && excludeIdentities[taskFileIdentity(file.Path)] {
			continue
		}
		root, rel, prefix := taskFileDiskRootAndRel(t.ItemDir, file)
		if root == "" || isSwapStageDir(root) || rel == "" || isStageSubpath(rel) {
			continue
		}
		rel = taskFileIdentity(rel)
		isTemp := isTempStagingPath(rel)
		// Always clean owned temporary staging files (e.g. .trace-*.m4s or *.stage.part)
		// even if they reached "completed" before the task was canceled or failed.
		if !taskFileOwned(file) || file.Status == "skipped" || (file.Status == "completed" && !isTemp) {
			continue
		}
		candidates := []string{
			rel + ".part",
			rel + ".part.part",
			rel + ".raw",
			rel + ".raw.part",
			rel + stageSuffix,
			rel + stageSuffix + ".part",
			rel + origSuffix,
			rel + origSuffix + ".part",
		}
		if isTemp {
			candidates = append(candidates, rel)
		}
		for _, pending := range candidates {
			pendingKey := pending
			if prefix != "" {
				pendingKey = prefix + pending
			}
			if len(excludeIdentities) > 0 && (excludeIdentities[taskFileIdentity(pendingKey)] || excludeIdentities[taskFileIdentity(taskFileIdentity(pendingKey))]) {
				continue
			}
			partPath, err := library.ResolveItemPath(root, pending)
			if err == nil {
				_ = os.Remove(partPath)
			}
		}
	}
}

func mergePartRecords(existing []library.VideoPartRecord, added library.VideoPartRecord) []library.VideoPartRecord {
	out := make([]library.VideoPartRecord, 0, len(existing)+1)
	replaced := false
	for _, p := range existing {
		if p.Page == added.Page || (p.CID > 0 && p.CID == added.CID) {
			out = append(out, added)
			replaced = true
		} else {
			out = append(out, p)
		}
	}
	if !replaced {
		out = append(out, added)
	}
	return out
}

func mergeMediaFiles(existing []library.MediaFile, added []library.MediaFile) []library.MediaFile {
	byPath := make(map[string]library.MediaFile, len(existing)+len(added))
	var order []string
	for _, m := range existing {
		byPath[m.Path] = m
		order = append(order, m.Path)
	}
	for _, m := range added {
		if _, seen := byPath[m.Path]; !seen {
			order = append(order, m.Path)
		}
		byPath[m.Path] = m
	}
	out := make([]library.MediaFile, 0, len(order))
	for _, p := range order {
		out = append(out, byPath[p])
	}
	return out
}

func audioRank(id int) int {
	switch id {
	case 30251:
		return 5
	case 30250:
		return 4
	case 30280:
		return 3
	case 30232:
		return 2
	case 30216:
		return 1
	}
	return 0
}

func isStopError(err error) bool {
	return site.IsKind(err, site.ErrKindRiskControl) || site.IsKind(err, site.ErrKindRateLimited) || site.IsKind(err, site.ErrKindAuthRequired)
}

func isStorageError(err error) bool {
	if err == nil {
		return false
	}
	var pathErr *os.PathError
	var linkErr *os.LinkError
	return errors.As(err, &pathErr) ||
		errors.As(err, &linkErr) ||
		site.IsKind(err, site.ErrKindStorage)
}

func targetQuality(quality string) int {
	return site.BilibiliTargetQnForSetting(quality)
}
