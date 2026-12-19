package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/x"
	"trace.invalid/trace/internal/testutil"
)

// synthRecentXUserID returns a snowflake user rest_id created daysAgo days ago, so
// the account floor keeps the synthetic search range to two 30-day windows.
func synthRecentXUserID(t *testing.T, daysAgo int) (string, time.Time) {
	t.Helper()
	created := time.Now().UTC().AddDate(0, 0, -daysAgo)
	sf, err := x.EncodeSnowflakeFromTimestamp(uint64(created.UnixMilli()), 1, 1, 7)
	testutil.NoError(t, err)
	return sf.ID, utcDay(created)
}

func synthXSearchTweet(id, uid, handle, text, inReplyTo string) string {
	legacy := fmt.Sprintf(`"id_str":%q,"user_id_str":%q,"created_at":"Fri May 17 05:00:00 +0000 2024","full_text":%q`, id, uid, text)
	if inReplyTo != "" {
		legacy += fmt.Sprintf(`,"in_reply_to_status_id_str":%q,"in_reply_to_user_id_str":"3000000000000000009"`, inReplyTo)
	}
	return fmt.Sprintf(`{"__typename":"Tweet","rest_id":%q,"core":{"user_results":{"result":%s}},"legacy":{%s}}`,
		id, synthXUserCoreJSON(uid, handle, "Search Creator", "", "bio", 5000), legacy)
}

func synthXSearchEnvelope(entries ...string) string {
	return `{"data":{"search_by_raw_query":{"search_timeline":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[` + strings.Join(entries, ",") + `]}]}}}}}`
}

type xSearchCall struct {
	since, until, cursor string
}

func parseXSearchVars(r *http.Request) (xSearchCall, string) {
	var vars map[string]any
	_ = json.Unmarshal([]byte(r.URL.Query().Get("variables")), &vars)
	q, _ := vars["rawQuery"].(string)
	call := xSearchCall{}
	if c, ok := vars["cursor"].(string); ok {
		call.cursor = c
	}
	for _, f := range strings.Fields(q) {
		if v, ok := strings.CutPrefix(f, "since:"); ok {
			call.since = v
		}
		if v, ok := strings.CutPrefix(f, "until:"); ok {
			call.until = v
		}
	}
	return call, q
}

func TestXSearchSpacingAcrossTasks(t *testing.T) {
	b := &Backend{}
	testutil.NoError(t, b.waitForXSearch(context.Background()))
	first := b.xSearchLastRequest
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := b.waitForXSearch(ctx); err != context.DeadlineExceeded || first != b.xSearchLastRequest {
		t.Fatalf("second search ignored shared spacing: %v", err)
	}
}

func TestXSearchBackfillCursorRoundTripAndFloor(t *testing.T) {
	t.Parallel()
	st := xSearchCursorState{
		floor: time.Date(2010, 1, 2, 0, 0, 0, 0, time.UTC),
		until: time.Date(2024, 3, 4, 0, 0, 0, 0, time.UTC),
		inner: "DAADDAABCgABGc_Synth-Cursor_==",
	}
	c := formatXSearchCursor(st)
	if got := sanitizeQueueCursorForSite(site.X, c); got != c {
		t.Fatalf("compound cursor %q not persisted safely (got %q)", c, got)
	}
	long := formatXSearchCursor(xSearchCursorState{floor: st.floor, until: st.until, inner: strings.Repeat("A", 470) + "=="})
	if sanitizeQueueCursorForSite(site.X, long) != long {
		t.Fatalf("real-length (≈470 chars) X search cursor must persist")
	}
	back, ok := parseXSearchCursor(c)
	if !ok || !back.floor.Equal(st.floor) || !back.until.Equal(st.until) || back.inner != st.inner {
		t.Fatalf("round trip = %+v ok=%v", back, ok)
	}
	for _, bad := range []string{"", "xs1.20240101", "xs1.20240301.20240101", "xs2.20100101.20240101", "xs1.20000101.20240101", "posts-cursor"} {
		if _, ok := parseXSearchCursor(bad); ok {
			t.Fatalf("parse(%q) accepted", bad)
		}
	}
	if s := xSearchWindowSince(xSearchCursorState{floor: st.floor, until: st.until}); !s.Equal(st.until.AddDate(0, 0, -xSearchBackfillWindowDays)) {
		t.Fatalf("window since = %v", s)
	}
	if s := xSearchWindowSince(xSearchCursorState{floor: st.until.AddDate(0, 0, -3), until: st.until}); !s.Equal(st.until.AddDate(0, 0, -3)) {
		t.Fatalf("window since must clamp to floor, got %v", s)
	}
	if f := xAccountFloorDay("783214"); !f.Equal(xSearchFloorDefault) {
		t.Fatalf("pre-snowflake floor = %v", f)
	}
	id, day := synthRecentXUserID(t, 10)
	if f := xAccountFloorDay(id); !f.Equal(day) {
		t.Fatalf("snowflake floor = %v, want %v", f, day)
	}
	if got := cacheQueueListLabel("x", CacheQueueListXSearchBackfill); got != "搜索补全更早帖子" {
		t.Fatalf("label = %q", got)
	}
	if _, list, _, err := normalizeCacheQueueTarget("x", CacheQueueListXSearchBackfill, id); err != nil || list != CacheQueueListXSearchBackfill {
		t.Fatalf("normalize = %q err=%v", list, err)
	}
	if _, _, _, err := normalizeCacheQueueTarget("weibo", CacheQueueListXSearchBackfill, "5001234567"); err == nil {
		t.Fatal("search_backfill must be X-only")
	}
}

// TestXSearchBackfillWalksWindowsBackwardDedupesAndCaches runs the manual search
// backfill end to end through the cache queue: contiguous descending windows, one
// SearchTimeline request per page, replies and duplicate IDs dropped, own posts
// cached via the reused list plan, and a clean completion at the account floor.
func TestXSearchBackfillWalksWindowsBackwardDedupesAndCaches(t *testing.T) {
	t.Parallel()
	uid, floor := synthRecentXUserID(t, 45)
	const handle = "synth_searcher"
	const (
		postA = "1791257321273790001"
		postR = "1791257321273790002"
		postC = "1791257321273790003"
	)
	h := newXServiceTestHarness(t, func(opts *Options) { opts.DisableBgWorkers = false })
	h.backend.xSearchMinInterval = -1
	h.loginX(t)

	var (
		mu    sync.Mutex
		calls []xSearchCall
	)
	floorDay := floor.Format(x.SearchDateLayout)
	h.mu.Lock()
	h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/"+x.OpUserByRestId):
			_, _ = w.Write([]byte(synthXUserResultEnvelope(uid, handle, "Search Creator", "", "bio", 5000)))
			return true
		case strings.HasSuffix(r.URL.Path, "/"+x.OpSearchTimeline):
			call, q := parseXSearchVars(r)
			if !strings.HasPrefix(q, "from:"+handle+" ") {
				t.Errorf("rawQuery = %q", q)
			}
			mu.Lock()
			calls = append(calls, call)
			mu.Unlock()
			older := call.since == floorDay
			switch {
			case call.cursor == "" && !older:
				_, _ = w.Write([]byte(synthXSearchEnvelope(
					synthXTweetEntry("tweet-"+postA, synthXSearchTweet(postA, uid, handle, "Search original A", "")),
					synthXTweetEntry("tweet-"+postR, synthXSearchTweet(postR, uid, handle, "Reply R", "1791257321273700009")),
					synthXCursorEntry("cursor-top-1", "Top", "SRCH_TOP"),
					synthXCursorEntry("cursor-bottom-1", "Bottom", "SRCH_W1_P2"),
				)))
			case call.cursor == "" && older:
				_, _ = w.Write([]byte(synthXSearchEnvelope(
					synthXTweetEntry("tweet-"+postA, synthXSearchTweet(postA, uid, handle, "Search original A", "")),
					synthXTweetEntry("tweet-"+postC, synthXSearchTweet(postC, uid, handle, "Search original C", "")),
					synthXCursorEntry("cursor-bottom-1", "Bottom", "SRCH_W2_P2"),
				)))
			default:
				_, _ = w.Write([]byte(synthXSearchEnvelope(
					synthXCursorEntry("cursor-top-2", "Top", "SRCH_TOP"),
					synthXCursorEntry("cursor-bottom-2", "Bottom", call.cursor+"_END"),
				)))
			}
			return true
		}
		return false
	}
	h.mu.Unlock()

	plan, err := h.backend.PlanXSearchBackfill(uid)
	if err != nil || plan.Windows != 2 || plan.StartsFromCached || plan.Floor != floorDay {
		t.Fatalf("plan = %+v err=%v, want 2 windows from today to floor %s", plan, err, floorDay)
	}
	task, err := h.backend.EnqueueCacheQueue(context.Background(), CacheQueueRequest{Site: "x", List: CacheQueueListXSearchBackfill, User: uid, UserName: "Search Creator"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if task.List != CacheQueueListXSearchBackfill || task.ListLabel != "搜索补全更早帖子" || !strings.HasPrefix(task.Cursor, "xs1.") {
		t.Fatalf("task = %+v", task)
	}
	dup, err := h.backend.EnqueueXSearchBackfill(context.Background(), CacheQueueRequest{User: uid})
	if err != nil || dup.ID != task.ID {
		t.Fatalf("re-enqueue must return the unfinished task: %+v err=%v", dup, err)
	}
	final := waitQueueTerminal(t, h.backend, task.ID)
	if final.Status != CacheQueueCompleted {
		t.Fatalf("final = %+v, want completed", final)
	}
	if !strings.Contains(final.Note, "最早") {
		t.Fatalf("note = %q, want floor completion note", final.Note)
	}
	if final.CachedCount != 2 {
		t.Fatalf("cached = %d, want 2 (A and C; reply and duplicate dropped)", final.CachedCount)
	}
	for _, id := range []string{postA, postC} {
		if _, ok, _ := h.backend.lib.GetItem(x.PostItemKey(id)); !ok {
			t.Fatalf("post %s not cached", id)
		}
	}
	if _, ok, _ := h.backend.lib.GetItem(x.PostItemKey(postR)); ok {
		t.Fatal("reply must not be cached by search backfill")
	}

	// Queue page requests are automatic ("cache_queue") and charged to X's hourly quota,
	// exactly like the user-triggered "全部缓存" queue (subscriptions design §3).
	if used := h.backend.SchedulerStatuses()["x"].HourlyQuotaUsed; used < 4 {
		t.Fatalf("X hourly quota used = %d, want >= 4 SearchTimeline pages charged", used)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 4 {
		t.Fatalf("SearchTimeline calls = %+v, want 4 (2 windows × 2 pages)", calls)
	}
	if calls[0].cursor != "" || calls[1].cursor != "SRCH_W1_P2" || calls[2].cursor != "" || calls[3].cursor != "SRCH_W2_P2" {
		t.Fatalf("cursor sequence = %+v", calls)
	}
	if calls[0].since != calls[1].since || calls[2].until != calls[0].since || calls[2].since != floorDay {
		t.Fatalf("windows not contiguous/descending: %+v", calls)
	}
}

// TestXSearchBackfillMidWindowErrorsRetrySameCursorAndResume: after a mid-window
// error the queue re-sends the same X cursor. That retry is not cursor stagnation
// and must not stop the task: a rate-limit shell goes to waiting_backoff, a
// recoverable read error pauses (cursor kept), and resuming finishes the window.
func TestXSearchBackfillMidWindowErrorsRetrySameCursorAndResume(t *testing.T) {
	t.Parallel()
	uid, _ := synthRecentXUserID(t, 20) // floor within one 30-day window
	const handle = "synth_retry"
	const postA = "1791257321273790101"
	h := newXServiceTestHarness(t, func(opts *Options) { opts.DisableBgWorkers = false })
	h.backend.xSearchMinInterval = -1
	h.loginX(t)

	var (
		mu    sync.Mutex
		calls []xSearchCall
		p2Hit int
	)
	h.mu.Lock()
	h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/"+x.OpUserByRestId):
			_, _ = w.Write([]byte(synthXUserResultEnvelope(uid, handle, "Retry Creator", "", "bio", 5000)))
			return true
		case strings.HasSuffix(r.URL.Path, "/"+x.OpSearchTimeline):
			call, _ := parseXSearchVars(r)
			mu.Lock()
			calls = append(calls, call)
			hit := 0
			if call.cursor == "SRCH_P2" {
				p2Hit++
				hit = p2Hit
			}
			mu.Unlock()
			switch {
			case call.cursor == "":
				_, _ = w.Write([]byte(synthXSearchEnvelope(
					synthXTweetEntry("tweet-"+postA, synthXSearchTweet(postA, uid, handle, "Retry original A", "")),
					synthXCursorEntry("cursor-bottom-1", "Bottom", "SRCH_P2"),
				)))
			case hit == 1:
				// Fake empty shell: rate-limit symptom.
				_, _ = w.Write([]byte(`{"data":{"search_by_raw_query":{}}}`))
			case hit == 2:
				// Only another author's posts: read error ("account may be renamed").
				_, _ = w.Write([]byte(synthXSearchEnvelope(
					synthXTweetEntry("tweet-1791257321273790199", synthXSearchTweet("1791257321273790199", "3000000000000000077", "someone_else", "Other", "")),
					synthXCursorEntry("cursor-bottom-x", "Bottom", "SRCH_OTHER"),
				)))
			default:
				_, _ = w.Write([]byte(synthXSearchEnvelope(
					synthXCursorEntry("cursor-bottom-2", "Bottom", "SRCH_P2_END"),
				)))
			}
			return true
		}
		return false
	}
	h.mu.Unlock()

	task, err := h.backend.EnqueueXSearchBackfill(context.Background(), CacheQueueRequest{User: uid, UserName: "Retry Creator"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	backoff := waitQueuePredicate(t, h.backend, task.ID, "waiting_backoff", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueWaitingBackoff
	})
	if !strings.HasSuffix(backoff.Cursor, "|SRCH_P2") {
		t.Fatalf("cursor after page 1 = %q, want window cursor ending in SRCH_P2", backoff.Cursor)
	}
	if _, err := h.backend.ResumeCacheQueue(task.ID); err != nil {
		t.Fatalf("resume after backoff: %v", err)
	}
	paused := waitQueuePredicate(t, h.backend, task.ID, "paused search_error", func(q CacheQueueTask) bool {
		return q.Status == CacheQueuePaused || q.Status == CacheQueueStopped || q.Status == CacheQueueCompleted
	})
	if paused.Status != CacheQueuePaused || paused.PauseReason != xSearchBackfillPauseReason || paused.Cursor != backoff.Cursor {
		t.Fatalf("retry of the same cursor must pause resumably with progress kept: %+v", paused)
	}
	if !strings.Contains(paused.StopReason, "可点继续") {
		t.Fatalf("pause text = %q, want resumable wording", paused.StopReason)
	}
	if _, err := h.backend.ResumeCacheQueue(task.ID); err != nil {
		t.Fatalf("resume after pause: %v", err)
	}
	// The failed probe left X's site backoff in place, so the resumed task waits
	// for it; the user's next "继续" is the one-shot manual probe (DEC-089).
	again := waitQueuePredicate(t, h.backend, task.ID, "waiting_backoff again", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueWaitingBackoff || q.Status == CacheQueueCompleted
	})
	if again.Status == CacheQueueWaitingBackoff {
		if again.Cursor != backoff.Cursor {
			t.Fatalf("cursor changed while waiting: %+v", again)
		}
		if _, err := h.backend.ResumeCacheQueue(task.ID); err != nil {
			t.Fatalf("probe resume: %v", err)
		}
	}
	final := waitQueueTerminal(t, h.backend, task.ID)
	if final.Status != CacheQueueCompleted || final.CachedCount != 1 {
		t.Fatalf("final = %+v, want completed with post A cached", final)
	}
	if _, ok, _ := h.backend.lib.GetItem(x.PostItemKey("1791257321273790199")); ok {
		t.Fatal("another author's post must not be cached")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 4 || p2Hit != 3 {
		t.Fatalf("SearchTimeline calls = %+v (SRCH_P2 sent %d times), want page 1 then the same cursor 3 times", calls, p2Hit)
	}
}

// TestXSearchBackfillStopsOnRateLimitAndKeepsProgress: a rate-limit response must
// stop requests (waiting_backoff) with the persisted window cursor unchanged.
func TestXSearchBackfillStopsOnRateLimitAndKeepsProgress(t *testing.T) {
	t.Parallel()
	uid, _ := synthRecentXUserID(t, 45)
	h := newXServiceTestHarness(t, func(opts *Options) { opts.DisableBgWorkers = false })
	h.backend.xSearchMinInterval = -1
	h.loginX(t)
	var (
		mu       sync.Mutex
		searches int
	)
	h.mu.Lock()
	h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/"+x.OpUserByRestId):
			_, _ = w.Write([]byte(synthXUserResultEnvelope(uid, "synth_rl", "RL Creator", "", "bio", 5000)))
			return true
		case strings.HasSuffix(r.URL.Path, "/"+x.OpSearchTimeline):
			mu.Lock()
			searches++
			mu.Unlock()
			// Fake empty shell: a rate-limit symptom, never an empty window.
			_, _ = w.Write([]byte(`{"data":{"search_by_raw_query":{}}}`))
			return true
		}
		return false
	}
	h.mu.Unlock()

	task, err := h.backend.EnqueueXSearchBackfill(context.Background(), CacheQueueRequest{User: uid, UserName: "RL Creator"})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	startCursor := task.Cursor
	got := waitQueuePredicate(t, h.backend, task.ID, "waiting_backoff", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueWaitingBackoff
	})
	if got.Cursor != startCursor || got.CachedCount != 0 {
		t.Fatalf("progress changed on rate limit: %+v (start cursor %q)", got, startCursor)
	}
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	n := searches
	mu.Unlock()
	if n != 1 {
		t.Fatalf("SearchTimeline requests = %d, want exactly 1 before stopping", n)
	}
	if _, err := h.backend.CancelCacheQueue(task.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
}
