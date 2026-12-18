package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/x"
)

// Manual X SearchTimeline date-range backfill (DEC-111): a user-triggered cache
// queue list that walks `from:<handle> since:<day> until:<day>` windows backward
// to reach posts older than the ~3,200-post UserTweets visible limit. It reuses
// the creator-list queue (pacing, hourly quota, per-site backoff, auth pause,
// resume after restart, cancel) and the X list-plan candidates; it is never
// started by scheduled checks or full-cache rules.
const (
	CacheQueueListXSearchBackfill = "search_backfill"

	xSearchBackfillWindowDays = 30
	// xSearchBackfillMinInterval spaces SearchTimeline requests well below the
	// observed 50 requests / 15 minutes per-operation window (DEC-077 check).
	xSearchBackfillMinInterval = 30 * time.Second
	// xSearchBackfillMaxPagesPerWindow stops (never skips) a window that keeps
	// paging, so a misbehaving cursor cannot loop on the quota.
	xSearchBackfillMaxPagesPerWindow = 100
	// maxConsecutiveEmptySearchWindows allows long posting gaps (each empty
	// window is one paced request); termination is guaranteed by the date floor.
	maxConsecutiveEmptySearchWindows = 400

	xSearchCursorPrefix = "xs1"
	xSearchCursorDay    = "20060102"
)

// xSearchFloorDefault is the earliest day any X post can exist.
var xSearchFloorDefault = time.Date(2006, 3, 21, 0, 0, 0, 0, time.UTC)

// XSearchBackfillPlan describes the date range a manual search backfill would walk (0 network requests).
type XSearchBackfillPlan struct {
	RestID           string `json:"restId"`
	Until            string `json:"until"` // exclusive newest day, YYYY-MM-DD
	Floor            string `json:"floor"` // oldest day, YYYY-MM-DD
	Windows          int    `json:"windows"`
	StartsFromCached bool   `json:"startsFromCached"`
}

type xSearchCursorState struct {
	floor time.Time
	until time.Time
	inner string
}

func formatXSearchCursor(st xSearchCursorState) string {
	c := xSearchCursorPrefix + "." + st.floor.UTC().Format(xSearchCursorDay) + "." + st.until.UTC().Format(xSearchCursorDay)
	if inner := strings.TrimSpace(st.inner); inner != "" {
		c += "|" + inner
	}
	return c
}

func parseXSearchCursor(c string) (xSearchCursorState, bool) {
	head, inner, _ := strings.Cut(strings.TrimSpace(c), "|")
	parts := strings.Split(head, ".")
	if len(parts) != 3 || parts[0] != xSearchCursorPrefix {
		return xSearchCursorState{}, false
	}
	floor, err1 := time.Parse(xSearchCursorDay, parts[1])
	until, err2 := time.Parse(xSearchCursorDay, parts[2])
	if err1 != nil || err2 != nil || !floor.Before(until) || floor.Before(xSearchFloorDefault) {
		return xSearchCursorState{}, false
	}
	return xSearchCursorState{floor: floor.UTC(), until: until.UTC(), inner: strings.TrimSpace(inner)}, true
}

func utcDay(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

func xSearchWindowSince(st xSearchCursorState) time.Time {
	since := st.until.AddDate(0, 0, -xSearchBackfillWindowDays)
	if since.Before(st.floor) {
		return st.floor
	}
	return since
}

// xAccountFloorDay derives the oldest searchable day from the account's rest_id:
// snowflake user IDs (issued since ~2013) encode their creation time; older
// sequential IDs fall back to X's launch day.
func xAccountFloorDay(restID string) time.Time {
	sf, err := x.ParseSnowflakeID(restID)
	if err != nil || !sf.IsSnowflake || sf.Timestamp.Before(time.Date(2011, 1, 1, 0, 0, 0, 0, time.UTC)) {
		return xSearchFloorDefault
	}
	return utcDay(sf.Timestamp)
}

// oldestCachedXPostDay returns the publish day of the oldest locally cached own
// (non-forwarded) X post of restID, so the backfill starts where UserTweets stopped.
func (b *Backend) oldestCachedXPostDay(restID string) (time.Time, bool) {
	if b == nil || b.lib == nil {
		return time.Time{}, false
	}
	items, err := b.lib.ListItems(library.FeedFilter{Site: string(site.X), AuthorUID: restID, Sort: "oldest", Limit: 50, MetaOnly: true})
	if err != nil {
		return time.Time{}, false
	}
	for _, meta := range items {
		if meta.Via != nil || meta.PubTs <= 0 {
			continue
		}
		ts := meta.PubTs
		if ts > 1e12 {
			ts /= 1000
		}
		return utcDay(time.Unix(ts, 0)), true
	}
	return time.Time{}, false
}

// PlanXSearchBackfill computes the window range a manual search backfill for
// restID would walk; it reads only local data.
func (b *Backend) PlanXSearchBackfill(restID string) (XSearchBackfillPlan, error) {
	uid, err := site.NormalizeUID(site.X, restID)
	if err != nil {
		return XSearchBackfillPlan{}, &site.Error{Site: site.X, Kind: site.ErrKindBadRequest, Message: "X 用户 rest_id 无效"}
	}
	floor := xAccountFloorDay(uid)
	until := utcDay(time.Now()).AddDate(0, 0, 1)
	fromCached := false
	if oldest, ok := b.oldestCachedXPostDay(uid); ok {
		// +1 day overlap: X evaluates since/until in its own day boundaries.
		if cand := oldest.AddDate(0, 0, 1); cand.Before(until) {
			until = cand
			fromCached = true
		}
	}
	if !floor.Before(until) {
		return XSearchBackfillPlan{}, &site.Error{Site: site.X, Kind: site.ErrKindBadRequest, Message: "已缓存的最早帖子已早于账号注册时间，没有更早的日期可以搜索"}
	}
	days := int(until.Sub(floor).Hours() / 24)
	return XSearchBackfillPlan{
		RestID:           uid,
		Until:            until.Format(x.SearchDateLayout),
		Floor:            floor.Format(x.SearchDateLayout),
		Windows:          (days + xSearchBackfillWindowDays - 1) / xSearchBackfillWindowDays,
		StartsFromCached: fromCached,
	}, nil
}

// EnqueueXSearchBackfill starts (or returns the unfinished) manual search
// backfill queue task for one X account. Only an explicit user action calls it.
func (b *Backend) EnqueueXSearchBackfill(ctx context.Context, req CacheQueueRequest) (CacheQueueTask, error) {
	_ = ctx
	if err := b.requireDesktop(); err != nil {
		return CacheQueueTask{}, err
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return CacheQueueTask{}, err
	}
	normSite, normList, normUser, err := normalizeCacheQueueTarget(string(site.X), CacheQueueListXSearchBackfill, req.User)
	if err != nil {
		return CacheQueueTask{}, err
	}
	if err := b.requireSiteLogin(normSite); err != nil {
		return CacheQueueTask{}, err
	}
	if task, ok := b.FindCacheQueueTask(string(normSite), normUser, normList); ok {
		return task, nil
	}
	plan, err := b.PlanXSearchBackfill(normUser)
	if err != nil {
		return CacheQueueTask{}, err
	}
	pager, err := b.buildQueuePager(normSite, normList, normUser, req.UserName)
	if err != nil {
		return CacheQueueTask{}, err
	}
	floor, _ := time.Parse(x.SearchDateLayout, plan.Floor)
	until, _ := time.Parse(x.SearchDateLayout, plan.Until)
	req.Site = string(normSite)
	req.List = normList
	req.Cursor = formatXSearchCursor(xSearchCursorState{floor: floor, until: until})
	req.HasMore = true
	req.CompletionNote = ""
	req.XPosts = nil
	req.Origin = ""
	if strings.TrimSpace(req.AvatarURL) != "" {
		b.rememberQueueAvatar(string(normSite), normUser, req.AvatarURL)
	}
	b.logInfo(fmt.Sprintf("cache_queue.x_search_backfill enqueue windows=%d from_cached=%t", plan.Windows, plan.StartsFromCached))
	return b.enqueueCacheQueueWithPager(normSite, normList, normUser, req, nil, pager)
}

func (b *Backend) xSearchSpacing() time.Duration {
	switch {
	case b == nil || b.xSearchMinInterval == 0:
		return xSearchBackfillMinInterval
	case b.xSearchMinInterval < 0:
		return 0
	default:
		return b.xSearchMinInterval
	}
}

// All manual search tasks share the same X client. Recheck after waking
// because another task may have taken the next request slot.
func (b *Backend) waitForXSearch(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		b.xSearchMu.Lock()
		wait := b.xSearchSpacing() - time.Since(b.xSearchLastRequest)
		if wait <= 0 {
			b.xSearchLastRequest = time.Now()
			b.xSearchMu.Unlock()
			return nil
		}
		b.xSearchMu.Unlock()
		if err := site.ContextSleep(ctx, wait); err != nil {
			return err
		}
	}
}

// buildXSearchBackfillPager pages one SearchTimeline request per call, walking
// date windows backward from the persisted compound cursor
// ("xs1.<floor>.<until>[|<X Bottom cursor>]").
func (b *Backend) buildXSearchBackfillPager(uid string) queuePager {
	seen := make(map[string]bool)
	var (
		windowKey   string
		windowPages int
		handle      string
	)
	return func(ctx context.Context, cursor string) ([]queueCandidate, string, bool, error) {
		st, ok := parseXSearchCursor(cursor)
		if !ok {
			return nil, "", false, &site.Error{Site: site.X, Kind: site.ErrKindBadRequest, Message: "搜索补全进度无效，请取消后重新开始"}
		}
		if handle == "" {
			// Resolved once per run; a later rename is caught by SearchUserPosts'
			// author check instead of re-reading the profile on every page.
			prof, err := b.x.GetUserByRestId(ctx, uid)
			if err != nil {
				return nil, "", false, err
			}
			if prof.Protected {
				return nil, "", false, &site.Error{Site: site.X, Kind: site.ErrKindForbidden, Message: "该 X 账号受保护，无法按日期搜索其帖子"}
			}
			handle = prof.ScreenName
		}
		since := xSearchWindowSince(st)
		key := since.Format(xSearchCursorDay) + "-" + st.until.Format(xSearchCursorDay)
		if key != windowKey {
			windowKey, windowPages = key, 0
		}
		// Cursor stagnation is detected by SearchUserPosts on each successful
		// response (request cursor vs. returned Bottom cursor) and ends the
		// window there. Re-sending the same cursor after an error (backoff,
		// network retry, pause/resume) is a legitimate retry, not stagnation.
		// The cap counts successful pages only, for the same reason.
		if windowPages >= xSearchBackfillMaxPagesPerWindow {
			return nil, "", false, &site.Error{Site: site.X, Kind: site.ErrKindUnavailable, Message: "单个日期窗口翻页次数过多，已停止搜索补全", Err: errXSearchWindowPageCap}
		}
		if err := b.waitForXSearch(ctx); err != nil {
			return nil, "", false, &site.Error{Site: site.X, Kind: site.ErrKindNetwork, Message: "请求等待被取消", Err: err}
		}
		page, err := b.x.SearchUserPosts(ctx, x.SearchUserPostsRequest{
			RestID:     uid,
			ScreenName: handle,
			Since:      since,
			Until:      st.until,
			Cursor:     st.inner,
			SeenIDs:    seen,
		})
		if err != nil {
			// Re-read the profile on the next attempt (e.g. after a rename).
			handle = ""
			return nil, "", false, err
		}
		if page.UncertainEmpty {
			return nil, "", false, &site.Error{
				Site:    site.X,
				Kind:    site.ErrKindRiskControl,
				Message: firstNonEmpty(page.UncertainReason, "X 搜索返回不确定的空结果，可能被拦截或登录已失效"),
			}
		}
		windowPages++
		out := make([]queueCandidate, 0, len(page.Posts))
		for i := range page.Posts {
			out = append(out, b.xPostQueueCandidate(page.Posts[i]))
		}
		if page.HasMore && strings.TrimSpace(page.NextCursor) != "" {
			return out, formatXSearchCursor(xSearchCursorState{floor: st.floor, until: st.until, inner: page.NextCursor}), true, nil
		}
		if !since.After(st.floor) {
			setQueueStepCompletionNote(ctx, "已按日期搜索到账号最早可能的发帖日期")
			return out, "", false, nil
		}
		return out, formatXSearchCursor(xSearchCursorState{floor: st.floor, until: since}), true, nil
	}
}

// xSearchBackfillPauseReason marks a search backfill paused by a read error
// that may clear up (network exhaustion, a schema hiccup, an account rename);
// the user resumes it from the saved cursor. Not auto-resumed on startup.
const xSearchBackfillPauseReason = "search_error"

// errXSearchWindowPageCap marks the per-window page cap; resuming would hit it
// again without a request, so it stops instead of pausing.
var errXSearchWindowPageCap = errors.New("x search backfill: per-window page cap reached")

// xSearchBackfillPagerErrorPausable reports whether a non-retryable pager error
// on an X search backfill pauses the entry (resumable, cursor kept) instead of
// stopping it. Deterministic failures (invalid saved progress, protected
// account) still stop: resuming them could never succeed.
func xSearchBackfillPagerErrorPausable(siteID site.ID, list string, err error) bool {
	if siteID != site.X || list != CacheQueueListXSearchBackfill || err == nil {
		return false
	}
	if errors.Is(err, errXSearchWindowPageCap) {
		return false
	}
	switch site.KindOf(err) {
	case site.ErrKindBadRequest, site.ErrKindForbidden:
		return false
	}
	return true
}

func maxConsecutiveEmptyPagesFor(list string) int {
	if list == CacheQueueListXSearchBackfill {
		return maxConsecutiveEmptySearchWindows
	}
	return maxConsecutiveEmptyQueuePages
}
