package service

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/douyin"
)

const backfillReviewPause = "backfill_review"
const emptyDetailEvidence = "作品详情为空，未确认风控"

// BackfillIssue describes one failed detail lookup. Never retain raw responses or media URLs.
type BackfillIssue struct {
	ItemKey   string `json:"itemKey"`
	Title     string `json:"title"`
	CheckedAt string `json:"checkedAt"`
	Local     string `json:"local"`
	Missing   string `json:"missing"`
	Response  string `json:"response"`
	CanDefer  bool   `json:"canDefer,omitempty"`
	Deferred  bool   `json:"deferred,omitempty"`
}

// Reason also handles older summaries that only captured the HTTP status.
func (issue BackfillIssue) Reason() string {
	if issue.CanDefer {
		return "站点未返回作品详情，原因未知。"
	}
	parts := strings.SplitN(issue.Response, " · ", 3)
	if len(parts) != 3 || !strings.HasPrefix(parts[0], "HTTP ") {
		return issue.Response
	}
	if parts[2] == "未取得明确风控证据" {
		if status, err := strconv.Atoi(strings.TrimPrefix(parts[0], "HTTP ")); err == nil && status >= 400 {
			return backfillRequestReason(site.ErrKindNetwork, status)
		}
	}
	return parts[2]
}

func backfillRequestReason(kind string, status int) string {
	switch {
	case kind == site.ErrKindAuthRequired || status == 401:
		return "抖音登录状态已失效，请重新登录"
	case kind == site.ErrKindRateLimited || status == 429 || status == 444:
		return "抖音请求过于频繁，请稍后再试"
	case status >= 500:
		return fmt.Sprintf("抖音服务端暂时不可用（HTTP %d）", status)
	case kind == site.ErrKindNetwork && status >= 400:
		return fmt.Sprintf("抖音接口返回 HTTP %d", status)
	}
	return ""
}

func cleanBackfillIssues(rec cacheQueueRecord, clean func(string) string) []BackfillIssue {
	if rec.Site != string(site.Douyin) || !isSiteBackfillRecord(rec) {
		return nil
	}
	var issues []BackfillIssue
	for _, issue := range rec.BackfillIssues {
		if sanitizeItemKey(issue.ItemKey) == "" {
			continue
		}
		issue.Title = clean(issue.Title)
		issue.CheckedAt = sanitizeCursorFallbackRFC3339(issue.CheckedAt)
		issue.Local = clean(issue.Local)
		issue.Missing = clean(issue.Missing)
		issue.Response = clean(issue.Response)
		issues = append(issues, issue)
	}
	return issues
}

func deferredIssues(issues []BackfillIssue) []BackfillIssue {
	var deferred []BackfillIssue
	for _, issue := range issues {
		if issue.Deferred {
			deferred = append(deferred, issue)
		}
	}
	return deferred
}

func reviewDeferredOutcome() stepOutcome {
	return stepOutcome{kind: stepPause, pauseReason: backfillReviewPause, clearActive: true,
		stopReason: "其余作品已处理，暂存作品可逐条复查，或继续复查全部。", saveOp: "backfill_review"}
}

func (m *cacheQueueManager) douyinBackfillIssue(item library.ItemMetadata, title string, diag douyin.ResponseDiagnostics, evidence string) BackfillIssue {
	issue := BackfillIssue{ItemKey: item.ItemKey, Title: m.sanitizeText(title), CheckedAt: m.nowRFC3339(), Response: evidence}
	if diag.HTTPStatus > 0 {
		issue.Response = fmt.Sprintf("HTTP %d · %d 字节 · %s", diag.HTTPStatus, diag.BodyBytes, evidence)
	}
	if diag.MissingWorkDetail && evidence == emptyDetailEvidence {
		issue.CanDefer = true
		if diag.WorkFields != "" {
			issue.Response += " · 响应字段 " + diag.WorkFields
		}
	}
	if item.Site == "" {
		issue.Local = "未读到本地清单"
		issue.Missing = "无法确定"
		return issue
	}
	counts := map[string]int{}
	for _, media := range item.Media {
		counts[media.Role]++
	}
	var parts []string
	for _, role := range []struct{ key, label string }{{"image", "图片"}, {"video", "视频"}, {"motion", "实况"}, {"cover", "封面"}, {"audio", "音频"}} {
		if n := counts[role.key]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s × %d", role.label, n))
		}
	}
	if len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("登记文件 %d 个", len(item.Media)))
	}
	if item.PubTs > 0 {
		parts = append(parts, "发布于 "+time.Unix(item.PubTs, 0).Format("2006-01-02 15:04"))
	}
	issue.Local = strings.Join(parts, " · ")
	var gaps []string
	if library.ItemHasMissingMediaIDs(item) {
		var pages []string
		for i, pg := range item.NotePages {
			if (pg.Image != "" || pg.Video != "" || pg.Motion != "") && library.NotePageMediaID(item, i) == "" {
				pages = append(pages, strconv.Itoa(i+1))
			}
		}
		gap := "缺少媒体标识（mediaId）"
		if len(pages) > 0 {
			gap = "第 " + strings.Join(pages, "、") + " 页" + gap
		}
		gaps = append(gaps, gap)
	}
	for _, missing := range item.Missing {
		gaps = append(gaps, m.sanitizeText(missing.Item+" "+missing.Reason))
	}
	if len(item.Missing) == 0 && library.NeedsCompletion(item) {
		gaps = append(gaps, "本地附件或分页未全部完成")
	}
	if target := library.SiteCacheStandardVersion(item.Site, item.Kind); item.CacheStandardVersion < target {
		gaps = append(gaps, fmt.Sprintf("缓存标准 v%d 待核对至 v%d", item.CacheStandardVersion, target))
	}
	issue.Missing = strings.Join(gaps, "，")
	return issue
}

// Older queues only kept the active key and summary until the second stop.
func (m *cacheQueueManager) restoreBackfillIssue(rec *cacheQueueRecord) {
	if rec.Site != string(site.Douyin) || !isSiteBackfillRecord(*rec) || len(rec.BackfillIssues) > 0 || rec.ActiveItemKey == "" || !strings.HasPrefix(rec.StopReason, emptyDetailEvidence) {
		return
	}
	var item library.ItemMetadata
	if m.b != nil && m.b.lib != nil {
		item, _, _ = m.b.lib.GetItem(rec.ActiveItemKey)
	}
	item.ItemKey = rec.ActiveItemKey
	issue := m.douyinBackfillIssue(item, rec.ActiveTitle, douyin.ResponseDiagnostics{MissingWorkDetail: true}, emptyDetailEvidence)
	issue.CheckedAt = rec.UpdatedAt
	rec.BackfillIssues = []BackfillIssue{issue}
}

// SetBackfillDeferred changes only this queue round. A waiting task keeps its deadline.
func (b *Backend) SetBackfillDeferred(id, itemKey string, deferred bool) (CacheQueueTask, error) {
	if itemKey == "" {
		return CacheQueueTask{}, invalidBackfillAction()
	}
	return b.resumeCacheQueue(id, itemKey, deferred)
}

func (q CacheQueueTask) ReviewingDeferred() bool {
	return q.Status == CacheQueuePaused && q.PauseReason == backfillReviewPause
}

func (q CacheQueueTask) CanDeferBackfill() bool {
	return (q.Status == CacheQueueWaitingBackoff || (q.Status == CacheQueuePaused && q.PauseReason == "risk_control")) && strings.HasPrefix(q.StopReason, emptyDetailEvidence)
}

func invalidBackfillAction() error {
	return &site.Error{Kind: site.ErrKindBadRequest, Message: "补全状态已变化，请刷新队列后再操作"}
}

func updateBackfillIssues(rec *cacheQueueRecord, key string, deferItem bool) error {
	if rec.Site != string(site.Douyin) || !isSiteBackfillRecord(*rec) || len(rec.ActiveDownloadIDs) > 0 {
		return invalidBackfillAction()
	}
	issues := slices.Clone(rec.BackfillIssues)
	i := slices.IndexFunc(issues, func(issue BackfillIssue) bool { return issue.ItemKey == key })
	if i < 0 || issues[i].Deferred == deferItem {
		return invalidBackfillAction()
	}
	if deferItem {
		if !issues[i].CanDefer || (rec.Status != CacheQueueWaitingBackoff && rec.PauseReason != "risk_control") || !strings.HasPrefix(rec.StopReason, emptyDetailEvidence) {
			return invalidBackfillAction()
		}
		issues[i].Deferred = true
		rec.ActiveItemKey = ""
		rec.ActiveTitle = ""
		rec.StopReason = "该作品已暂存，退避结束后自动继续其余作品"
	} else {
		if rec.PauseReason != backfillReviewPause {
			return invalidBackfillAction()
		}
		issues = slices.Delete(issues, i, i+1)
	}
	rec.BackfillIssues = issues
	return nil
}

// Only skip between work items. Never drop an in-flight download.
func (q CacheQueueTask) CanSkipBackfillAuthor() bool {
	return q.Site == string(site.Douyin) && q.List == CacheQueueListSiteBackfill && q.ActiveDownloadID == "" &&
		(q.Status == CacheQueueWaiting || q.Status == CacheQueueQueued || q.Status == CacheQueueWaitingBackoff || q.Status == CacheQueuePaused)
}

// SkipBackfillAuthor uses the original author regardless of subscription or repost source.
func (b *Backend) SkipBackfillAuthor(id, itemKey, authorUID string) (int, error) {
	if err := b.requireDesktop(); err != nil {
		return 0, err
	}
	if err := b.requireSiteLogin(site.Douyin); err != nil {
		return 0, err
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return 0, err
	}
	uid, err := site.NormalizeUID(site.Douyin, authorUID)
	if err != nil || b.queue == nil || uid == "self" {
		return 0, invalidBackfillAction()
	}
	candidates, err := b.scanSiteBackfillCandidates(site.Douyin, nil)
	if err != nil {
		return 0, err
	}
	keys := map[string]bool{}
	for _, item := range candidates {
		if strings.TrimSpace(item.Author.UID) == uid {
			keys[item.ItemKey] = true
		}
	}
	if !keys[itemKey] {
		return 0, invalidBackfillAction()
	}
	m := b.queue
	m.mu.Lock()
	result, count, err := m.skipAuthorLocked(id, itemKey, keys, candidates)
	m.mu.Unlock()
	if err == nil {
		m.notifyState(result)
		m.wakeSite(site.Douyin)
	}
	return count, err
}

func (m *cacheQueueManager) skipAuthorLocked(id, itemKey string, keys map[string]bool, candidates []library.ItemMetadata) (cacheQueueRecord, int, error) {
	var entry *cacheQueueEntry
	for _, e := range m.tasks {
		if e.rec.ID == id {
			entry = e
			break
		}
	}
	if entry == nil {
		return cacheQueueRecord{}, 0, invalidBackfillAction()
	}
	task := m.toDTOLocked(entry)
	if !task.CanSkipBackfillAuthor() || !slices.ContainsFunc(task.BackfillIssues, func(issue BackfillIssue) bool { return issue.ItemKey == itemKey && issue.CanDefer }) {
		return cacheQueueRecord{}, 0, invalidBackfillAction()
	}
	processed := collectProcessedKeysLocked(entry)
	if processed[itemKey] {
		return cacheQueueRecord{}, 0, invalidBackfillAction()
	}
	prev := entry.rec
	rec := &entry.rec
	rec.ProcessedKeys = slices.Clone(prev.ProcessedKeys)
	for key := range keys {
		if !processed[key] {
			rec.ProcessedKeys = append(rec.ProcessedKeys, key)
		}
	}
	count := len(rec.ProcessedKeys) - len(prev.ProcessedKeys)
	rec.SkippedCount += count
	removedCurrent := false
	rec.BackfillIssues = nil
	for _, issue := range prev.BackfillIssues {
		if keys[issue.ItemKey] {
			removedCurrent = removedCurrent || !issue.Deferred
		} else {
			rec.BackfillIssues = append(rec.BackfillIssues, issue)
		}
	}
	if keys[rec.ActiveItemKey] {
		rec.ActiveItemKey = ""
		rec.ActiveTitle = ""
	}
	rec.UpdatedAt = m.nowRFC3339()
	rec.Note = fmt.Sprintf("本轮已跳过该作者 %d 条，已保留本地缓存", count)
	if removedCurrent && task.CanDeferBackfill() {
		if task.Status == CacheQueueWaitingBackoff {
			rec.StopReason = "退避结束后自动继续其他作者"
		} else {
			rec.Status = CacheQueueQueued
			rec.StopReason = ""
			rec.PauseReason = ""
			rec.BackfillConsecRiskStops = 0
		}
	}
	if task.ReviewingDeferred() && len(rec.BackfillIssues) == 0 {
		rec.PauseReason = ""
		rec.StopReason = ""
		// A standard upgrade releases previously processed authors while retaining
		// deferred items. The last deferred author need not be the last candidate.
		pending := slices.ContainsFunc(candidates, func(item library.ItemMetadata) bool {
			return !processed[item.ItemKey] && !keys[item.ItemKey]
		})
		if pending {
			rec.Status = CacheQueueQueued
			rec.BackfillConsecRiskStops = 0
		} else {
			rec.Status = CacheQueueCompleted
			clearBackfillCompletionRecordLocked(entry)
		}
	}
	if err := m.saveLocked(); err != nil {
		entry.rec = prev
		return cacheQueueRecord{}, 0, err
	}
	if job, ok := entry.strategy.(*siteBackfillJob); ok {
		job.state.matched = slices.DeleteFunc(job.state.matched, func(match siteBackfillMatchedItem) bool { return keys[match.itemKey] })
	}
	return entry.rec, count, nil
}
