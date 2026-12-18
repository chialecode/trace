package x

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"trace.invalid/trace/internal/site"
)

// SearchDateLayout is the UTC calendar-day layout used by X search `since:` / `until:` operators.
const SearchDateLayout = "2006-01-02"

// SearchUserPostsRequest configures one page of the manual X SearchTimeline
// date-range backfill (`from:<handle> since:<day> until:<day>`, DEC-111).
// Since is inclusive and Until is exclusive (X search semantics); both are
// truncated to UTC calendar days.
type SearchUserPostsRequest struct {
	RestID     string
	ScreenName string
	Since      time.Time
	Until      time.Time
	Cursor     string
	Count      int
	SeenIDs    map[string]bool
}

// SearchUserPostsPage is one validated SearchTimeline page for a single date window.
//
// Truth table (never treat an error as an empty window):
//   - Missing/empty `search_by_raw_query`, `search_timeline` or `timeline` wrappers
//     are rate-limit fake shells and return an ErrKindRateLimited error.
//   - Envelope errors (88/429 rate limit, 226/326 challenge, 401/32 auth) are
//     classified by doGraphQL and returned as errors.
//   - Instructions without any entry/cursor instruction, or a page with 0 tweets
//     and no cursor entries, are UncertainEmpty (callers must stop, not advance).
//   - Entries carrying only cursor-* items with 0 tweets are a genuine empty window
//     (WindowEmpty on the first page, window end on later pages).
type SearchUserPostsPage struct {
	Posts           []Post `json:"posts"`
	NextCursor      string `json:"nextCursor,omitempty"`
	HasMore         bool   `json:"hasMore"`
	CursorStagnated bool   `json:"cursorStagnated,omitempty"`
	WindowEmpty     bool   `json:"windowEmpty,omitempty"`
	RawTweetCount   int    `json:"rawTweetCount"`
	UncertainEmpty  bool   `json:"uncertainEmpty,omitempty"`
	UncertainReason string `json:"uncertainReason,omitempty"`
}

// BuildUserSearchQuery returns the raw X search query for one creator date window.
func BuildUserSearchQuery(screenName string, since, until time.Time) string {
	return fmt.Sprintf("from:%s since:%s until:%s",
		strings.TrimPrefix(strings.TrimSpace(screenName), "@"),
		since.UTC().Format(SearchDateLayout),
		until.UTC().Format(SearchDateLayout))
}

func truncateUTCDay(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

// SearchUserPosts fetches one page of a creator's posts inside one date window via
// GraphQL SearchTimeline ("Latest" product). It is reserved for the user-triggered
// manual search backfill queue (DEC-111): exactly one GraphQL request per call, under
// X's serial gate, pacing, per-operation x-rate-limit brake and (for automatic queue
// contexts) the hourly quota. Only the target creator's own original posts and quotes
// are returned (replies and other authors are dropped, matching UserTweets "posts").
func (c *Client) SearchUserPosts(ctx context.Context, req SearchUserPostsRequest) (*SearchUserPostsPage, error) {
	normID, err := site.NormalizeUID(SiteID, req.RestID)
	if err != nil {
		return nil, &site.Error{Site: SiteID, Kind: site.ErrKindBadRequest, Message: "无效的 X 用户 rest_id"}
	}
	handle := strings.TrimPrefix(strings.TrimSpace(req.ScreenName), "@")
	if !reValidXScreenName.MatchString(handle) {
		return nil, &site.Error{Site: SiteID, Kind: site.ErrKindBadRequest, Message: "无效的 X 用户名，无法按日期搜索"}
	}
	since := truncateUTCDay(req.Since)
	until := truncateUTCDay(req.Until)
	if req.Since.IsZero() || req.Until.IsZero() || !since.Before(until) {
		return nil, &site.Error{Site: SiteID, Kind: site.ErrKindBadRequest, Message: "X 搜索日期范围无效"}
	}
	count := req.Count
	if count <= 0 {
		count = DefaultTimelinePageCount
	}
	reqCursor := strings.TrimSpace(req.Cursor)
	query := BuildUserSearchQuery(handle, since, until)
	vars := map[string]any{
		"rawQuery":    query,
		"count":       count,
		"querySource": "typed_query",
		"product":     "Latest",
	}
	if reqCursor != "" {
		vars["cursor"] = reqCursor
	}
	c.rememberUserHandle(normID, handle)

	gqlResp, err := c.doGraphQL(ctx, graphqlRequest{
		operation: OpSearchTimeline,
		variables: vars,
		referer:   "https://x.com/search?q=" + url.QueryEscape(query) + "&src=typed_query&f=live",
	})
	if err != nil {
		return nil, err
	}
	return c.parseSearchTimelineData(ctx, gqlResp.data, normID, reqCursor, req.SeenIDs)
}

func (c *Client) searchShellError(ctx context.Context, endpoint, msg string) error {
	se := &site.Error{
		Site:     SiteID,
		Kind:     site.ErrKindRateLimited,
		Endpoint: endpoint,
		Message:  msg,
	}
	c.ReportAutomaticError(ctx, se)
	return se
}

func extractSearchTimelineInstructions(rawData json.RawMessage) (instrs []rawTimelineInstruction, stage string, err error) {
	var dataMap map[string]json.RawMessage
	if err := decodeJSONUseNumber(rawData, &dataMap); err != nil {
		return nil, "data", err
	}
	rawQuery, ok := dataMap["search_by_raw_query"]
	if !ok || isJSONNull(rawQuery) {
		return nil, "search_by_raw_query", nil
	}
	var queryMap map[string]json.RawMessage
	if err := decodeJSONUseNumber(rawQuery, &queryMap); err != nil {
		return nil, "search_by_raw_query", err
	}
	rawTL, ok := queryMap["search_timeline"]
	if !ok || isJSONNull(rawTL) {
		return nil, "search_timeline", nil
	}
	var tlWrap struct {
		Timeline *struct {
			Instructions *[]rawTimelineInstruction `json:"instructions"`
		} `json:"timeline"`
	}
	if err := decodeJSONUseNumber(rawTL, &tlWrap); err != nil {
		return nil, "search_timeline", err
	}
	if tlWrap.Timeline == nil || tlWrap.Timeline.Instructions == nil {
		return nil, "timeline", nil
	}
	return *tlWrap.Timeline.Instructions, "", nil
}

func (c *Client) parseSearchTimelineData(ctx context.Context, rawData json.RawMessage, normID, reqCursor string, seen map[string]bool) (*SearchUserPostsPage, error) {
	endpoint := site.SanitizeEndpoint(c.endpoints.GraphQLBase + "/" + OpSearchTimeline)
	instructions, missing, err := extractSearchTimelineInstructions(rawData)
	if err != nil {
		return nil, &site.Error{
			Site:     SiteID,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: endpoint,
			Message:  "解析 X 搜索时间线响应失败",
			Err:      err,
		}
	}
	if missing != "" {
		return nil, c.searchShellError(ctx, endpoint, fmt.Sprintf("X 搜索响应缺少 %s，疑似触发限流空壳，已停止请求", missing))
	}

	if seen == nil {
		seen = make(map[string]bool)
	}
	var (
		posts            []Post
		rawTweetCount    int
		unseenRawCount   int
		foreignRawCount  int
		hasEntryInstr    bool
		hasCursorEntry   bool
		nextCursor       string
		topCursor        string
		acceptedOwnTweet bool
	)
	pageSeen := make(map[string]bool)
	malformed := false
	accept := func(p *Post) {
		if p == nil || (!p.Unavailable && p.ID == "") {
			malformed = true
			return
		}
		if p.Unavailable {
			return
		}
		rawTweetCount++
		if seen[p.ID] || pageSeen[p.ID] {
			return
		}
		unseenRawCount++
		if p.Author.RestID != normID {
			// `from:<handle>` can match another account after a rename; never cache it.
			foreignRawCount++
			return
		}
		acceptedOwnTweet = true
		pageSeen[p.ID] = true
		// Same scope as UserTweets "posts": replies are dropped (x.md §15.1 #11).
		if !p.IsRetweet && p.InReplyToStatusID != "" {
			return
		}
		posts = append(posts, *p)
	}
	acceptItem := func(id string, ic *rawTimelineItemContent) {
		if ic != nil && (hasNonEmptyRawJSON(ic.PromotedMetadata) || ic.TombstoneInfo != nil) {
			return
		}
		if ic == nil || ic.TweetResults == nil {
			if strings.HasPrefix(id, "tweet-") || (ic != nil && (ic.ItemType == "TimelineTweet" || ic.Typename == "TimelineTweet")) {
				malformed = true
			}
			return
		}
		accept(c.parseTweetResult(ic.TweetResults.Result, 0))
	}

	for _, instr := range instructions {
		switch instr.instructionType() {
		case "TimelineReplaceEntry":
			if instr.Entry != nil {
				hasEntryInstr = true
				if extractCursorsFromEntry(instr.Entry, &topCursor, &nextCursor) {
					hasCursorEntry = true
				}
			}
		case "TimelineAddEntries":
			hasEntryInstr = true
			for i := range instr.Entries {
				entry := &instr.Entries[i]
				if extractCursorsFromEntry(entry, &topCursor, &nextCursor) {
					hasCursorEntry = true
					continue
				}
				if isPromotedOrNoiseEntryID(entry.EntryID) {
					continue
				}
				switch entry.Content.contentType() {
				default:
					if strings.HasPrefix(entry.EntryID, "tweet-") {
						malformed = true
					}
				case "TimelineTimelineItem":
					acceptItem(entry.EntryID, entry.Content.ItemContent)
				case "TimelineTimelineModule":
					if isRecommendationModule(entry.EntryID, entry.Content.DisplayType) {
						continue
					}
					for _, modItem := range entry.Content.Items {
						if isPromotedOrNoiseEntryID(modItem.EntryID) {
							continue
						}
						acceptItem(modItem.EntryID, modItem.Item.ItemContent)
					}
				}
			}
		case "TimelineAddToModule":
			hasEntryInstr = true
			for _, modItem := range instr.ModuleItems {
				if isPromotedOrNoiseEntryID(modItem.EntryID) {
					continue
				}
				acceptItem(modItem.EntryID, modItem.Item.ItemContent)
			}
		}
	}
	if malformed {
		return nil, &site.Error{Site: SiteID, Kind: site.ErrKindSchemaChanged, Endpoint: endpoint, Message: "X 搜索结果包含无法解析的帖子，已暂停补全"}
	}
	if posts == nil {
		posts = []Post{}
	}

	if !hasEntryInstr || (rawTweetCount == 0 && !hasCursorEntry) {
		reason := "X 搜索响应缺少条目指令，疑似静默降级，已停止本次补全"
		if hasEntryInstr {
			reason = "X 搜索返回 0 条帖子且缺少翻页游标，疑似静默降级，已停止本次补全"
		}
		return &SearchUserPostsPage{
			Posts:           posts,
			NextCursor:      reqCursor,
			HasMore:         reqCursor != "",
			UncertainEmpty:  true,
			UncertainReason: reason,
		}, nil
	}
	if unseenRawCount > 0 && foreignRawCount == unseenRawCount && !acceptedOwnTweet {
		return nil, &site.Error{
			Site:     SiteID,
			Kind:     site.ErrKindUnavailable,
			Endpoint: endpoint,
			Message:  "X 搜索结果的作者与目标账号不一致（账号可能已改名），已停止补全",
		}
	}

	// Commit deduplication only after the entire page is accepted.
	for id := range pageSeen {
		seen[id] = true
	}
	cursorStagnated := xCursorStagnated(reqCursor, nextCursor)
	page := &SearchUserPostsPage{
		Posts:           posts,
		RawTweetCount:   rawTweetCount,
		CursorStagnated: cursorStagnated,
	}
	if rawTweetCount == 0 {
		// Cursor-only entries: a genuinely empty window (page 1) or the window end.
		page.WindowEmpty = reqCursor == ""
		return page, nil
	}
	if unseenRawCount == 0 || cursorStagnated || isZeroXCursor(nextCursor) {
		return page, nil
	}
	page.NextCursor = nextCursor
	page.HasMore = true
	return page, nil
}
