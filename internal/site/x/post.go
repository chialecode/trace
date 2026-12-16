package x

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"trace.invalid/trace/internal/site"
)

// Rule types mapped per docs/research/x.md §15.1 #10.
const (
	RuleTypeForward = "forward"
	RuleTypeVideo   = "video"
	RuleTypeDraw    = "draw"
	RuleTypeWord    = "word"
)

// Media item kinds within an X post's ordered media list (up to 4 items).
const (
	MediaKindPhoto = "photo"
	MediaKindGIF   = "gif"
	MediaKindVideo = "video"
)

// Rich card kinds for degraded non-media card attachments (x.md §5.5).
const (
	CardKindVote    = "vote"
	CardKindWebpage = "webpage"
	CardKindArticle = "article"
	CardKindLive    = "live"
)

const (
	// MaxThreadDepth caps same-author self-reply thread stitching to guard against pathological chains.
	MaxThreadDepth = 50

	// HLSOnlyNoticeText is the exact user-facing notice when a video only exposes HLS/m3u8 (x.md §15.1 #15).
	HLSOnlyNoticeText = "这条视频只有分段流，暂不支持缓存"

	maxTweetNestingDepth = 3
)

var (
	reVideoDimInURL = regexp.MustCompile(`/(\d{2,5})x(\d{2,5})/`)
	rePollCardName  = regexp.MustCompile(`(?i)^poll[2-4]choice_`)
	reStatusIDSuff  = regexp.MustCompile(`(?i)/status(?:es)?/([0-9]+)(?:/(?:photo|video)/[0-9]+)?/?$`)
)

// AuthorSummary holds normalized X user metadata embedded in posts, timelines, and profiles.
type AuthorSummary struct {
	RestID         string `json:"restId"`
	ScreenName     string `json:"screenName"`
	Name           string `json:"name"`
	AvatarURL      string `json:"avatarUrl,omitempty"`
	Description    string `json:"description,omitempty"`
	Verified       bool   `json:"verified,omitempty"`
	IsBlueVerified bool   `json:"isBlueVerified,omitempty"`
	Protected      bool   `json:"protected,omitempty"`
	StatusesCount  int    `json:"statusesCount,omitempty"`
	MediaCount     int    `json:"mediaCount,omitempty"`
	FollowersCount int64  `json:"followersCount,omitempty"`
	FriendsCount   int64  `json:"friendsCount,omitempty"`
}

// PostStats holds online-only engagement counters (never persisted in snapshots per DEC-040).
type PostStats struct {
	ReplyCount    int64 `json:"replyCount"`
	RetweetCount  int64 `json:"retweetCount"`
	LikeCount     int64 `json:"likeCount"`
	QuoteCount    int64 `json:"quoteCount"`
	BookmarkCount int64 `json:"bookmarkCount"`
	ViewCount     int64 `json:"viewCount"`
}

// URLEntity holds one restored t.co -> expanded URL mapping from a post's entities.
type URLEntity struct {
	ShortURL    string `json:"shortUrl,omitempty"`
	ExpandedURL string `json:"expandedUrl,omitempty"`
	DisplayURL  string `json:"displayUrl,omitempty"`
}

// VideoVariant describes one video/GIF stream candidate from video_info.variants[].
// Ephemeral/CDN URLs are tagged json:"-" so they never persist into snapshots or logs.
type VideoVariant struct {
	ContentType string `json:"contentType"`
	Bitrate     int64  `json:"bitrate,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	Codec       string `json:"codec,omitempty"`
	URL         string `json:"-"`
}

// MediaItem represents one ordered media attachment (photo, animated_gif, or video, up to 4).
// All raw CDN download URLs are tagged json:"-" so signed URLs are never persisted.
type MediaItem struct {
	Index             int            `json:"index"` // 1-based original order
	MediaKey          string         `json:"mediaKey,omitempty"`
	Kind              string         `json:"kind"` // MediaKindPhoto, MediaKindGIF, MediaKindVideo
	GIF               bool           `json:"gif,omitempty"`
	FromOrigin        bool           `json:"fromOrigin,omitempty"`
	FromNestedOrigin  bool           `json:"fromNestedOrigin,omitempty"`
	Width             int            `json:"width,omitempty"`
	Height            int            `json:"height,omitempty"`
	DurationMS        int64          `json:"durationMs,omitempty"`
	DurationSec       int            `json:"durationSec,omitempty"`
	AltText           string         `json:"altText,omitempty"`
	PublicPreviewURL  string         `json:"publicPreviewUrl,omitempty"` // unsigned pbs.twimg.com preview only
	ImageURL          string         `json:"-"`                          // primary ?format=<ext>&name=orig (or preserved non-/media/ thumb)
	FallbackImageURLs []string       `json:"-"`                          // unused for /media/ originals (never fall back to recompressed copies)
	VideoURL          string         `json:"-"`                          // highest quality video/mp4 (empty if HLSOnly)
	VideoFallbackURLs []string       `json:"-"`                          // intentionally empty: lower-bitrate variants are not byte-identical mirrors
	VideoBitrate      int64          `json:"videoBitrate,omitempty"`
	VideoCodec        string         `json:"videoCodec,omitempty"`
	Variants          []VideoVariant `json:"variants,omitempty"`
	HLSOnly           bool           `json:"hlsOnly,omitempty"`
	HLSOnlyNotice     string         `json:"hlsOnlyNotice,omitempty"`
	HLSURL            string         `json:"-"`
	Unavailable       bool           `json:"unavailable,omitempty"`
	UnavailableReason string         `json:"unavailableReason,omitempty"`
}

// PollOption represents one option in an X poll card.
type PollOption struct {
	Position int    `json:"position"`
	Label    string `json:"label"`
	Votes    int64  `json:"votes,omitempty"`
}

// PollSummary holds online poll metadata extracted from a poll card.
type PollSummary struct {
	Options    []PollOption `json:"options"`
	EndTime    string       `json:"endTime,omitempty"`
	Final      bool         `json:"final,omitempty"`
	TotalVotes int64        `json:"totalVotes,omitempty"`
}

// RichCard represents a safely degraded non-media card (poll, URL card, X Article, Broadcast/Spaces).
// Degraded cards NEVER create video cache entries.
type RichCard struct {
	Kind        string `json:"kind"` // CardKindVote, CardKindWebpage, CardKindArticle, CardKindLive
	Label       string `json:"label"`
	Title       string `json:"title,omitempty"`
	Desc        string `json:"desc,omitempty"`
	URL         string `json:"url,omitempty"`
	CoverURL    string `json:"coverUrl,omitempty"`
	Unsupported bool   `json:"unsupported"`
}

// Post represents a normalized X post parsed from TweetDetail, UserTweets, Bookmarks, or Likes.
type Post struct {
	ID                      string        `json:"id"`
	Author                  AuthorSummary `json:"author"`
	CreatedAt               int64         `json:"createdAt"`
	CreatedAtRaw            string        `json:"createdAtRaw,omitempty"`
	Text                    string        `json:"text"`
	TextRaw                 string        `json:"textRaw,omitempty"`
	IsLongText              bool          `json:"isLongText,omitempty"`
	ConversationID          string        `json:"conversationId,omitempty"`
	InReplyToStatusID       string        `json:"inReplyToStatusId,omitempty"`
	InReplyToUserID         string        `json:"inReplyToUserId,omitempty"`
	InReplyToScreenName     string        `json:"inReplyToScreenName,omitempty"`
	SelfThreadID            string        `json:"selfThreadId,omitempty"`
	Pinned                  bool          `json:"pinned,omitempty"`
	IsPreviewDisplay        bool          `json:"isPreviewDisplay,omitempty"`
	VisibilityLabel         string        `json:"visibilityLabel,omitempty"`
	PossiblySensitive       bool          `json:"possiblySensitive,omitempty"`
	WithheldInCountries     []string      `json:"withheldInCountries,omitempty"`
	EditTweetIDs            []string      `json:"editTweetIds,omitempty"`
	IsEdited                bool          `json:"isEdited,omitempty"`
	IsRetweet               bool          `json:"isRetweet,omitempty"`
	IsQuote                 bool          `json:"isQuote,omitempty"`
	Retweeted               *Post         `json:"retweeted,omitempty"`
	Quoted                  *Post         `json:"quoted,omitempty"`
	QuotedRef               *QuotedRef    `json:"quotedRef,omitempty"`
	OriginUnavailable       bool          `json:"originUnavailable,omitempty"`
	OriginUnavailableReason string        `json:"originUnavailableReason,omitempty"`
	ThreadAncestors         []Post        `json:"threadAncestors,omitempty"`
	Thread                  []Post        `json:"thread,omitempty"`
	RuleType                string        `json:"ruleType"` // RuleTypeForward, RuleTypeVideo, RuleTypeDraw, RuleTypeWord
	Media                   []MediaItem   `json:"media,omitempty"`
	HasHLSOnlyVideo         bool          `json:"hasHlsOnlyVideo,omitempty"`
	Poll                    *PollSummary  `json:"poll,omitempty"`
	Card                    *RichCard     `json:"card,omitempty"`
	Article                 *Article      `json:"article,omitempty"`
	Stats                   PostStats     `json:"stats"`
	URLs                    []URLEntity   `json:"urls,omitempty"`
	CanonicalURL            string        `json:"canonicalUrl"`
	Unavailable             bool          `json:"unavailable,omitempty"`
	UnavailableReason       string        `json:"unavailableReason,omitempty"`
	UnavailableKind         string        `json:"unavailableKind,omitempty"`
}

// QuotedRef names a quoted post whose body the response left out. X does this
// for some nested quotes while the post itself is still visible, so a
// reference never means the quoted post is deleted (x.md §5.3).
type QuotedRef struct {
	ID         string `json:"id"`
	ScreenName string `json:"screenName,omitempty"`
	URL        string `json:"url"`
}

// HasUnresolvedQuote reports whether the post, or the origin it retweets or
// quotes, holds a quote known only by reference. Such a payload is not
// complete enough to plan a cache from.
func (p *Post) HasUnresolvedQuote() bool {
	if p == nil {
		return false
	}
	return p.QuotedRef != nil ||
		(p.Retweeted != nil && p.Retweeted.QuotedRef != nil) ||
		(p.Quoted != nil && p.Quoted.QuotedRef != nil)
}

// IsForward reports whether this post is a retweet or quote post (x.md §15.1 #9, #10).
func (p *Post) IsForward() bool {
	if p == nil {
		return false
	}
	return p.IsRetweet || p.IsQuote
}

// FullThreadText returns the full text of the post concatenated with any stitched same-author
// thread ancestors and self-reply continuations in chronological order.
func (p *Post) FullThreadText() string {
	if p == nil {
		return ""
	}
	parts := make([]string, 0, len(p.ThreadAncestors)+1+len(p.Thread))
	for _, a := range p.ThreadAncestors {
		if t := strings.TrimSpace(a.Text); t != "" {
			parts = append(parts, t)
		}
	}
	if t := strings.TrimSpace(p.Text); t != "" {
		parts = append(parts, t)
	}
	for _, r := range p.Thread {
		if t := strings.TrimSpace(r.Text); t != "" {
			parts = append(parts, t)
		}
	}
	return strings.Join(parts, "\n\n")
}

// EffectiveArticle resolves a full rich X Article attached to this post or
// (for retweets/quotes of an X Article) to its origin post.
func (p *Post) EffectiveArticle() (art *Article, fromOrigin bool) {
	art, fromOrigin, _ = p.effectiveArticleWithOrigin()
	return art, fromOrigin
}

func (p *Post) effectiveArticleWithOrigin() (art *Article, fromOrigin, fromNestedOrigin bool) {
	if p == nil {
		return nil, false, false
	}
	if p.Article != nil && p.Article.HasFullContent() {
		return p.Article, false, false
	}
	if p.IsRetweet && p.Retweeted != nil && !p.Retweeted.Unavailable {
		if p.Retweeted.Article != nil && p.Retweeted.Article.HasFullContent() {
			return p.Retweeted.Article, true, false
		}
		if p.Retweeted.Quoted != nil && !p.Retweeted.Quoted.Unavailable &&
			p.Retweeted.Quoted.Article != nil && p.Retweeted.Quoted.Article.HasFullContent() {
			return p.Retweeted.Quoted.Article, true, true
		}
	}
	if p.Quoted != nil && !p.Quoted.Unavailable && p.Quoted.Article != nil && p.Quoted.Article.HasFullContent() {
		return p.Quoted.Article, true, false
	}
	return nil, false, false
}

// EffectiveMediaWithOrigin resolves the ordered downloadable media list for a post,
// combining outer and origin media for retweets/quotes (including RT-of-Quote and
// embedded X Article videos/GIFs) while tagging FromOrigin and FromNestedOrigin accurately.
func (p *Post) EffectiveMediaWithOrigin() (items []MediaItem, singleVideo *MediaItem, videoFromOrigin bool) {
	if p == nil {
		return nil, nil, false
	}
	var all []MediaItem
	seenKeys := make(map[string]bool)
	appendTagged := func(src []MediaItem, fromOrigin, fromNestedOrigin bool) {
		for _, m := range src {
			if mk := strings.TrimSpace(m.MediaKey); mk != "" {
				if seenKeys[mk] {
					continue
				}
				seenKeys[mk] = true
			}
			cp := m
			cp.FromOrigin = fromOrigin
			cp.FromNestedOrigin = fromNestedOrigin
			cp.Index = len(all) + 1
			all = append(all, cp)
		}
	}

	if p.IsRetweet && p.Retweeted != nil && !p.Retweeted.Unavailable {
		appendTagged(p.Retweeted.Media, true, false)
		if p.Retweeted.Quoted != nil && !p.Retweeted.Quoted.Unavailable && len(p.Retweeted.Quoted.Media) > 0 {
			appendTagged(p.Retweeted.Quoted.Media, true, true)
		}
	} else {
		appendTagged(p.Media, false, false)
		if p.Quoted != nil && !p.Quoted.Unavailable && len(p.Quoted.Media) > 0 {
			appendTagged(p.Quoted.Media, true, false)
		}
	}

	effArt, artFromOrigin, artFromNestedOrigin := p.effectiveArticleWithOrigin()
	if effArt != nil && len(effArt.Videos) > 0 {
		appendTagged(effArt.Videos, artFromOrigin, artFromNestedOrigin)
	}

	if effArt == nil && len(all) == 1 && all[0].Kind == MediaKindVideo && !all[0].GIF && !all[0].HLSOnly && all[0].VideoURL != "" {
		v := all[0]
		return nil, &v, v.FromOrigin
	}
	return all, nil, false
}

// GetPost fetches a single X post (including note_tweet full text, retweets, quotes, media,
// degraded cards, and author self-reply thread) using ONLY GraphQL TweetDetail (x.md §15.1 #8).
// A quote the response names without a body is fetched once more by ID (resolveQuotedRefs).
func (c *Client) GetPost(ctx context.Context, statusID string) (*Post, error) {
	sf, err := ParseSnowflakeID(strings.TrimSpace(statusID))
	if err != nil {
		return nil, &site.Error{
			Site:    SiteID,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的 X 帖子编号",
		}
	}
	post, err := c.fetchTweetDetail(ctx, sf.ID)
	if err != nil {
		return nil, err
	}
	if err := c.resolveQuotedRefs(ctx, post); err != nil {
		return nil, err
	}
	return post, nil
}

// resolveQuotedRefs replaces each quote that the payload names without a body
// with the post fetched by its ID: first the post's own quote, then the quote
// inside the origin it retweets or quotes (including an origin fetched by the
// first step). Each costs one TweetDetail request, at most three in all;
// thread parts keep their references. A quoted post X reports as deleted or
// not viewable becomes an unavailable origin that keeps its ID; any other
// failure is returned (see quoteFetchError) so callers never store a
// half-read post.
func (c *Client) resolveQuotedRefs(ctx context.Context, post *Post) error {
	if post == nil {
		return nil
	}
	if err := c.resolveQuotedRef(ctx, post, post); err != nil {
		return err
	}
	for _, holder := range []*Post{post.Retweeted, post.Quoted} {
		if err := c.resolveQuotedRef(ctx, post, holder); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) resolveQuotedRef(ctx context.Context, root, holder *Post) error {
	if holder == nil || holder.QuotedRef == nil {
		return nil
	}
	ref := holder.QuotedRef
	quoted, err := c.fetchTweetDetail(ctx, ref.ID)
	if err != nil {
		if !isQuotedPostGone(err) {
			return quoteFetchError(err)
		}
		reason, kind := "引用的原帖已被删除或不可见", site.ErrKindUnavailable
		var se *site.Error
		if errors.As(err, &se) && se != nil {
			reason = firstNonEmpty(strings.TrimSpace(se.Message), reason)
			kind = firstNonEmpty(se.Kind, kind)
		}
		holder.Quoted = &Post{
			ID:                ref.ID,
			Author:            AuthorSummary{ScreenName: ref.ScreenName},
			CanonicalURL:      ref.URL,
			Unavailable:       true,
			UnavailableReason: reason,
			UnavailableKind:   kind,
		}
		holder.OriginUnavailable = true
		holder.OriginUnavailableReason = reason
		holder.QuotedRef = nil
		return nil
	}
	// An embedded quote never carries its author's self-reply thread.
	quoted.ThreadAncestors, quoted.Thread = nil, nil
	holder.Quoted = quoted
	holder.QuotedRef = nil
	if quoted.HasHLSOnlyVideo {
		holder.HasHLSOnlyVideo = true
		root.HasHLSOnlyVideo = true
	}
	return nil
}

// quoteFetchError keeps session-wide failures (rate limit, login, risk
// control, backoff, quota, schema change, network) as they are so callers back
// off as usual. Any other verdict concerns the quoted post, not the post that
// quotes it, so it becomes a retryable error instead of marking that visible
// post unavailable or forbidden.
func quoteFetchError(err error) error {
	var se *site.Error
	if !errors.As(err, &se) || se == nil {
		return err
	}
	switch se.Kind {
	case site.ErrKindUnavailable, site.ErrKindForbidden, site.ErrKindBlocked, site.ErrKindBadRequest:
	default:
		return err
	}
	return &site.Error{
		Site:     SiteID,
		Kind:     site.ErrKindNetwork,
		Endpoint: se.Endpoint,
		Message:  "补读引用的帖子失败：" + se.Message,
		Err:      err,
	}
}

// quotedPostGoneCodes are the X error codes that speak about one post or its
// author (not found, suspended, protected, blocked), never about the session.
var quotedPostGoneCodes = map[int]bool{34: true, 37: true, 50: true, 63: true, 136: true, 144: true, 161: true, 179: true, 219: true}

// isQuotedPostGone reports whether a TweetDetail error says the requested post
// itself is deleted or not viewable: a tombstone or TweetUnavailable focal
// entry, or one of quotedPostGoneCodes. Generic business errors and
// message-only matches do not count.
func isQuotedPostGone(err error) bool {
	if errors.Is(err, errFocalTweetUnavailable) {
		return true
	}
	var se *site.Error
	if !errors.As(err, &se) || (se.Kind != site.ErrKindUnavailable && se.Kind != site.ErrKindForbidden) {
		return false
	}
	return quotedPostGoneCodes[se.Code]
}

// errFocalTweetUnavailable marks a TweetDetail error built from the response's
// own tombstone or TweetUnavailable entry. An empty response is not one: it
// names nothing about the post.
var errFocalTweetUnavailable = errors.New("x: TweetDetail focal post unavailable")

func (c *Client) fetchTweetDetail(ctx context.Context, normID string) (*Post, error) {
	vars := map[string]any{
		"focalTweetId":                           normID,
		"with_rux_injections":                    false,
		"rankingMode":                            "Relevance",
		"includePromotedContent":                 false,
		"withCommunity":                          true,
		"withQuickPromoteEligibilityTweetFields": false,
		"withBirdwatchNotes":                     true,
		"withVoice":                              true,
		"withV2Timeline":                         true,
	}

	gqlResp, err := c.doGraphQL(ctx, graphqlRequest{
		operation:    OpTweetDetail,
		variables:    vars,
		fieldToggles: articleFieldToggles(),
		referer:      canonicalStatusURL("", normID),
	})
	if err != nil {
		return nil, err
	}

	return c.parseTweetDetailData(gqlResp.data, normID)
}

// ParseTweetDetailData parses a raw TweetDetail `data` JSON object for expectedStatusID.
// Exposed for clean synthetic fixture verification and offline parsing.
func (c *Client) ParseTweetDetailData(rawData []byte, expectedStatusID string) (*Post, error) {
	return c.parseTweetDetailData(rawData, expectedStatusID)
}

func (c *Client) parseTweetDetailData(rawData json.RawMessage, expectedStatusID string) (*Post, error) {
	endpoint := site.SanitizeEndpoint(c.endpoints.GraphQLBase + "/" + OpTweetDetail)

	var root struct {
		ThreadedConv *struct {
			Instructions []rawTimelineInstruction `json:"instructions"`
		} `json:"threaded_conversation_with_injections_v2"`
		ThreadedConvV1 *struct {
			Instructions []rawTimelineInstruction `json:"instructions"`
		} `json:"threaded_conversation_with_injections"`
	}
	if err := decodeJSONUseNumber(rawData, &root); err != nil {
		return nil, &site.Error{
			Site:     SiteID,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: endpoint,
			Message:  "解析 X TweetDetail 响应结构失败",
			Err:      err,
		}
	}

	var instructions []rawTimelineInstruction
	switch {
	case root.ThreadedConv != nil:
		instructions = root.ThreadedConv.Instructions
	case root.ThreadedConvV1 != nil:
		instructions = root.ThreadedConvV1.Instructions
	default:
		return nil, &site.Error{
			Site:     SiteID,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: endpoint,
			Message:  "X TweetDetail 响应缺少对话时间线指令",
		}
	}

	var (
		focalEntryCandidate *Post
		focalSlotMismatch   bool
		focalSlotActualID   string
		focalUnavailable    *Post
		orderedTweets       []*Post
		byID                = make(map[string]*Post)
	)

	recordTweet := func(p *Post) {
		if p == nil || p.Unavailable || p.ID == "" {
			return
		}
		if _, exists := byID[p.ID]; !exists {
			byID[p.ID] = p
			orderedTweets = append(orderedTweets, p)
		}
	}

	expectedEntryID := "tweet-" + expectedStatusID

	for _, instr := range instructions {
		instrType := instr.instructionType()
		if instrType != "TimelineAddEntries" && instrType != "TimelineAddToModule" {
			continue
		}

		// Handle direct entries.
		for _, entry := range instr.Entries {
			if isPromotedOrNoiseEntryID(entry.EntryID) {
				continue
			}
			cType := entry.Content.contentType()
			switch cType {
			case "TimelineTimelineItem":
				if entry.Content.ItemContent == nil || hasNonEmptyRawJSON(entry.Content.ItemContent.PromotedMetadata) {
					continue
				}
				if entry.Content.ItemContent.TweetResults == nil {
					continue
				}
				p := c.parseTweetResult(entry.Content.ItemContent.TweetResults.Result, 0)
				if p == nil {
					continue
				}
				isFocalSlot := entry.EntryID == expectedEntryID || strings.EqualFold(entry.Content.ItemContent.TweetDisplayType, "Tweet")
				if p.Unavailable {
					if entry.EntryID == expectedEntryID || focalUnavailable == nil {
						focalUnavailable = p
					}
					continue
				}
				recordTweet(p)
				if entry.EntryID == expectedEntryID {
					if p.ID != expectedStatusID {
						focalSlotMismatch = true
						focalSlotActualID = p.ID
					} else {
						focalEntryCandidate = p
					}
				} else if p.ID == expectedStatusID && focalEntryCandidate == nil {
					focalEntryCandidate = p
				} else if isFocalSlot && focalEntryCandidate == nil && !focalSlotMismatch {
					focalSlotMismatch = true
					focalSlotActualID = p.ID
				}

			case "TimelineTimelineModule":
				for _, modItem := range entry.Content.Items {
					if isPromotedOrNoiseEntryID(modItem.EntryID) {
						continue
					}
					ic := modItem.Item.ItemContent
					if ic == nil || hasNonEmptyRawJSON(ic.PromotedMetadata) || ic.TweetResults == nil {
						continue
					}
					p := c.parseTweetResult(ic.TweetResults.Result, 0)
					if p == nil {
						continue
					}
					if p.Unavailable {
						if p.ID == expectedStatusID && focalUnavailable == nil {
							focalUnavailable = p
						}
						continue
					}
					recordTweet(p)
					if p.ID == expectedStatusID && focalEntryCandidate == nil {
						focalEntryCandidate = p
					}
				}
			}
		}

		// Handle TimelineAddToModule items.
		for _, modItem := range instr.ModuleItems {
			if isPromotedOrNoiseEntryID(modItem.EntryID) {
				continue
			}
			ic := modItem.Item.ItemContent
			if ic == nil || hasNonEmptyRawJSON(ic.PromotedMetadata) || ic.TweetResults == nil {
				continue
			}
			p := c.parseTweetResult(ic.TweetResults.Result, 0)
			if p != nil && !p.Unavailable {
				recordTweet(p)
				if p.ID == expectedStatusID && focalEntryCandidate == nil {
					focalEntryCandidate = p
				}
			}
		}
	}

	// If focal tweet is unavailable / tombstone, return its classified single-target error.
	if focalEntryCandidate == nil && focalUnavailable != nil {
		kind := focalUnavailable.UnavailableKind
		if kind == "" {
			kind = site.ErrKindUnavailable
		}
		reason := firstNonEmpty(focalUnavailable.UnavailableReason, "该 X 帖子暂不可见")
		return nil, &site.Error{
			Site:     SiteID,
			Kind:     kind,
			Endpoint: endpoint,
			Message:  reason,
			Err:      errFocalTweetUnavailable,
		}
	}

	// Verify focal rest_id matches requested status_id (mismatch -> schema_changed per M7-K07!).
	if focalEntryCandidate == nil {
		if focalSlotMismatch || len(orderedTweets) > 0 {
			actual := focalSlotActualID
			if actual == "" && len(orderedTweets) > 0 {
				actual = orderedTweets[0].ID
			}
			return nil, &site.Error{
				Site:     SiteID,
				Kind:     site.ErrKindSchemaChanged,
				Endpoint: endpoint,
				Message:  fmt.Sprintf("X 返回的帖子 ID 与请求目标不一致（期望 %s，实际 %s）", expectedStatusID, actual),
			}
		}
		return nil, &site.Error{
			Site:     SiteID,
			Kind:     site.ErrKindUnavailable,
			Endpoint: endpoint,
			Message:  "该 X 帖子不存在或已被删除",
		}
	}

	if focalEntryCandidate.ID != expectedStatusID {
		return nil, &site.Error{
			Site:     SiteID,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: endpoint,
			Message:  fmt.Sprintf("X 返回的帖子 ID 与请求目标不一致（期望 %s，实际 %s）", expectedStatusID, focalEntryCandidate.ID),
		}
	}

	// Stitch author self-reply thread from TweetDetail entries (cycle-guarded, depth-capped,
	// strictly excluding replies from other users).
	stitchAuthorSelfReplyThread(focalEntryCandidate, orderedTweets, byID)
	return focalEntryCandidate, nil
}

// stitchAuthorSelfReplyThread stitches same-author ancestors and self-reply continuations
// onto focal using a visited set cycle guard and MaxThreadDepth (50) cap.
// Replies authored by any user other than focal.Author.RestID are strictly filtered out.
func stitchAuthorSelfReplyThread(focal *Post, ordered []*Post, byID map[string]*Post) {
	if focal == nil || focal.Author.RestID == "" {
		return
	}
	authorID := focal.Author.RestID

	// 1. Walk upward along same-author ancestors (if focal is mid-thread).
	visited := map[string]bool{focal.ID: true}
	var revAncestors []Post
	cur := focal
	for len(revAncestors) < MaxThreadDepth {
		parentID := cur.InReplyToStatusID
		if parentID == "" || visited[parentID] {
			break
		}
		parent, ok := byID[parentID]
		if !ok || parent == nil || parent.Unavailable || parent.Author.RestID != authorID {
			break
		}
		visited[parent.ID] = true
		revAncestors = append(revAncestors, *parent)
		cur = parent
	}
	if len(revAncestors) > 0 {
		anc := make([]Post, len(revAncestors))
		for i := range revAncestors {
			anc[i] = revAncestors[len(revAncestors)-1-i]
		}
		focal.ThreadAncestors = anc
	}

	// 2. Build same-author child index (in_reply_to_status_id -> ordered same-author replies).
	children := make(map[string][]*Post)
	for _, p := range ordered {
		if p == nil || p.Unavailable || p.ID == focal.ID {
			continue
		}
		if p.Author.RestID != authorID {
			continue
		}
		if p.InReplyToStatusID != "" {
			children[p.InReplyToStatusID] = append(children[p.InReplyToStatusID], p)
		}
	}

	// Walk downward along same-author self-reply chain starting from focal.ID.
	var continuations []Post
	queue := []*Post{focal}
	for len(queue) > 0 && len(continuations) < MaxThreadDepth {
		node := queue[0]
		queue = queue[1:]
		kids := children[node.ID]
		for _, kid := range kids {
			if len(continuations) >= MaxThreadDepth {
				break
			}
			if visited[kid.ID] {
				continue
			}
			visited[kid.ID] = true
			continuations = append(continuations, *kid)
			queue = append(queue, kid)
		}
	}
	if len(continuations) > 0 {
		focal.Thread = continuations
	}
}

// ---------- Raw GraphQL JSON Structures & Unwrapping ----------

type rawTimelineInstruction struct {
	Type        string                   `json:"type"`
	Typename    string                   `json:"__typename"`
	Entry       *rawTimelineEntry        `json:"entry"`
	Entries     []rawTimelineEntry       `json:"entries"`
	ModuleItems []rawTimelineModuleEntry `json:"moduleItems"`
}

func (i *rawTimelineInstruction) instructionType() string {
	if i == nil {
		return ""
	}
	if s := strings.TrimSpace(i.Type); s != "" {
		return s
	}
	return strings.TrimSpace(i.Typename)
}

type rawTimelineEntry struct {
	EntryID   string             `json:"entryId"`
	SortIndex string             `json:"sortIndex"`
	Content   rawTimelineContent `json:"content"`
}

type rawTimelineContent struct {
	EntryType   string                   `json:"entryType"`
	Typename    string                   `json:"__typename"`
	CursorType  string                   `json:"cursorType"`
	Value       string                   `json:"value"`
	DisplayType string                   `json:"displayType"`
	ItemContent *rawTimelineItemContent  `json:"itemContent"`
	Items       []rawTimelineModuleEntry `json:"items"`
}

func (c *rawTimelineContent) contentType() string {
	if c == nil {
		return ""
	}
	if s := strings.TrimSpace(c.EntryType); s != "" {
		return s
	}
	return strings.TrimSpace(c.Typename)
}

type rawTimelineModuleEntry struct {
	EntryID string `json:"entryId"`
	Item    struct {
		ItemContent *rawTimelineItemContent `json:"itemContent"`
	} `json:"item"`
}

type rawTimelineTombstoneInfo struct {
	RichText *struct {
		Text string `json:"text"`
	} `json:"richText"`
	Text *struct {
		Text string `json:"text"`
	} `json:"text"`
}

type rawTimelineItemContent struct {
	ItemType         string                    `json:"itemType"`
	Typename         string                    `json:"__typename"`
	TweetDisplayType string                    `json:"tweetDisplayType"`
	PromotedMetadata json.RawMessage           `json:"promotedMetadata"`
	TombstoneInfo    *rawTimelineTombstoneInfo `json:"tombstoneInfo"`
	TweetResults     *struct {
		Result json.RawMessage `json:"result"`
	} `json:"tweet_results"`
	UserResults *struct {
		Result json.RawMessage `json:"result"`
	} `json:"user_results"`
	List json.RawMessage `json:"list"`
}

type rawTweetResultNode struct {
	Typename   string          `json:"__typename"`
	RestID     string          `json:"rest_id"`
	Reason     string          `json:"reason"`
	Tweet      json.RawMessage `json:"tweet"`
	Tombstone  *rawTombstone   `json:"tombstone"`
	Core       *rawTweetCore   `json:"core"`
	Legacy     *rawTweetLegacy `json:"legacy"`
	NoteTweet  *rawNoteTweet   `json:"note_tweet"`
	QuotedRes  *rawTweetWrap   `json:"quoted_status_result"`
	QuotedRef  *rawTweetRef    `json:"quotedRefResult"`
	Card       *rawCardWrapper `json:"card"`
	Article    *rawArticleWrap `json:"article"`
	Views      *rawTweetViews  `json:"views"`
	EditCtrl   *rawEditControl `json:"edit_control"`
	LimActions json.RawMessage `json:"limitedActionResults"`
	// Preview display fields when TweetPreviewDisplay places data directly under tweet.
	Text      string          `json:"text"`
	CreatedAt string          `json:"created_at"`
	Entities  *rawEntitiesSet `json:"entities"`
}

type rawTombstone struct {
	Text *struct {
		Text string `json:"text"`
	} `json:"text"`
}

type rawTweetWrap struct {
	Result json.RawMessage `json:"result"`
}

type rawTweetRef struct {
	Result *struct {
		RestID string `json:"rest_id"`
	} `json:"result"`
}

type rawTweetCore struct {
	UserResults *struct {
		Result json.RawMessage `json:"result"`
	} `json:"user_results"`
}

type rawTweetViews struct {
	Count json.RawMessage `json:"count"`
	State string          `json:"state"`
}

type rawEditControl struct {
	EditTweetIDs       []string `json:"edit_tweet_ids"`
	EditControlInitial *struct {
		EditTweetIDs []string `json:"edit_tweet_ids"`
	} `json:"edit_control_initial"`
}

type rawNoteTweetInlineMedia struct {
	MediaID              json.RawMessage       `json:"media_id"`
	IDStr                string                `json:"id_str"`
	MediaKey             string                `json:"media_key"`
	Index                int                   `json:"index"`
	Type                 string                `json:"type"`
	URL                  string                `json:"url"`
	MediaURLHTTPS        string                `json:"media_url_https"`
	ExtAltText           string                `json:"ext_alt_text"`
	OriginalInfo         *rawMediaOriginalInfo `json:"original_info"`
	Sizes                *rawMediaSizes        `json:"sizes"`
	VideoInfo            *rawVideoInfo         `json:"video_info"`
	ExtMediaAvailability *rawMediaAvailability `json:"ext_media_availability"`
	MediaInfo            *rawArticleMediaInfo  `json:"media_info"`
}

type rawNoteTweetMedia struct {
	InlineMedia []rawNoteTweetInlineMedia `json:"inline_media"`
}

type rawNoteTweet struct {
	IsExpandable     bool `json:"is_expandable"`
	NoteTweetResults *struct {
		Result *struct {
			ID        string             `json:"id"`
			Text      string             `json:"text"`
			EntitySet *rawEntitiesSet    `json:"entity_set"`
			Media     *rawNoteTweetMedia `json:"media"`
		} `json:"result"`
	} `json:"note_tweet_results"`
}

type rawEntitiesSet struct {
	URLs  []rawURLEntity   `json:"urls"`
	Media []rawMediaEntity `json:"media"`
}

type rawURLEntity struct {
	URL         string `json:"url"`
	ExpandedURL string `json:"expanded_url"`
	UnwoundURL  string `json:"unwound_url"`
	DisplayURL  string `json:"display_url"`
	Unwound     *struct {
		URL string `json:"url"`
	} `json:"unwound"`
}

type rawQuotedPermalink struct {
	URL      string `json:"url"`
	Expanded string `json:"expanded"`
	Display  string `json:"display"`
}

type rawMediaOriginalInfo struct {
	Width  json.RawMessage `json:"width"`
	Height json.RawMessage `json:"height"`
}

type rawMediaSizes struct {
	Large *struct {
		W json.RawMessage `json:"w"`
		H json.RawMessage `json:"h"`
	} `json:"large"`
}

type rawVideoVariant struct {
	Bitrate     json.RawMessage `json:"bitrate"`
	ContentType string          `json:"content_type"`
	URL         string          `json:"url"`
}

type rawVideoInfo struct {
	DurationMillis json.RawMessage   `json:"duration_millis"`
	AspectRatio    []int             `json:"aspect_ratio"`
	Variants       []rawVideoVariant `json:"variants"`
}

type rawMediaAvailability struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

type rawMediaEntity struct {
	IDStr                string                `json:"id_str"`
	MediaKey             string                `json:"media_key"`
	Type                 string                `json:"type"` // "photo", "animated_gif", "video"
	URL                  string                `json:"url"`  // t.co media link in full_text
	MediaURLHTTPS        string                `json:"media_url_https"`
	ExtAltText           string                `json:"ext_alt_text"`
	OriginalInfo         *rawMediaOriginalInfo `json:"original_info"`
	Sizes                *rawMediaSizes        `json:"sizes"`
	VideoInfo            *rawVideoInfo         `json:"video_info"`
	ExtMediaAvailability *rawMediaAvailability `json:"ext_media_availability"`
}

type rawTweetLegacy struct {
	IDStr               string `json:"id_str"`
	UserIDStr           string `json:"user_id_str"`
	CreatedAt           string `json:"created_at"`
	FullText            string `json:"full_text"`
	ConversationIDStr   string `json:"conversation_id_str"`
	InReplyToStatusID   string `json:"in_reply_to_status_id_str"`
	InReplyToUserID     string `json:"in_reply_to_user_id_str"`
	InReplyToScreenName string `json:"in_reply_to_screen_name"`
	SelfThread          *struct {
		IDStr string `json:"id_str"`
	} `json:"self_thread"`
	IsQuoteStatus         bool                `json:"is_quote_status"`
	QuotedStatusIDStr     string              `json:"quoted_status_id_str"`
	QuotedStatusPermalink *rawQuotedPermalink `json:"quoted_status_permalink"`
	PossiblySensitive     bool                `json:"possibly_sensitive"`
	WithheldInCountries   []string            `json:"withheld_in_countries"`
	ReplyCount            json.RawMessage     `json:"reply_count"`
	RetweetCount          json.RawMessage     `json:"retweet_count"`
	FavoriteCount         json.RawMessage     `json:"favorite_count"`
	QuoteCount            json.RawMessage     `json:"quote_count"`
	BookmarkCount         json.RawMessage     `json:"bookmark_count"`
	Entities              *rawEntitiesSet     `json:"entities"`
	ExtendedEntities      *rawEntitiesSet     `json:"extended_entities"`
	RetweetedStatusRes    *rawTweetWrap       `json:"retweeted_status_result"`
}

type rawCardWrapper struct {
	RestID string `json:"rest_id"`
	Legacy *struct {
		Name          string `json:"name"`
		URL           string `json:"url"`
		BindingValues []struct {
			Key   string `json:"key"`
			Value struct {
				Type        string `json:"type"`
				StringValue string `json:"string_value"`
				BoolValue   bool   `json:"boolean_value"`
				ImageValue  *struct {
					URL string `json:"url"`
				} `json:"image_value"`
			} `json:"value"`
		} `json:"binding_values"`
	} `json:"legacy"`
}

// parseTweetResult unwraps X GraphQL tweet nodes strictly following x.md §5.2 #2 order:
//  1. TweetPreviewDisplay (FIRST — before checking result.tweet != nil!)
//  2. TweetTombstone / TweetUnavailable (SECOND)
//  3. TweetWithVisibilityResults / generic result.tweet wrapper (THIRD)
func (c *Client) parseTweetResult(raw json.RawMessage, depth int) *Post {
	if depth > maxTweetNestingDepth || isJSONNull(raw) {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) {
		return nil
	}

	cur := trimmed
	var visibilityLabel string

	for unwrapIter := 0; unwrapIter < 4; unwrapIter++ {
		var node rawTweetResultNode
		if err := decodeJSONUseNumber(cur, &node); err != nil {
			return nil
		}

		// Step 1 (FIRST): TweetPreviewDisplay — subscriber-only preview with data directly on node.Tweet (no full legacy!).
		if node.Typename == "TweetPreviewDisplay" {
			return c.parseTweetPreviewDisplay(&node)
		}

		// Step 2 (SECOND): TweetTombstone / TweetUnavailable.
		if node.Typename == "TweetTombstone" {
			reason := "该帖子已不可见或已被删除"
			if node.Tombstone != nil && node.Tombstone.Text != nil {
				if t := strings.TrimSpace(node.Tombstone.Text.Text); t != "" {
					reason = t
				}
			}
			return &Post{
				ID:                strings.TrimSpace(node.RestID),
				Unavailable:       true,
				UnavailableReason: reason,
				UnavailableKind:   classifyTombstoneKind(reason),
			}
		}
		if node.Typename == "TweetUnavailable" {
			kind, msg := ClassifyTweetUnavailableReason(node.Reason)
			return &Post{
				ID:                strings.TrimSpace(node.RestID),
				Unavailable:       true,
				UnavailableReason: msg,
				UnavailableKind:   kind,
			}
		}

		// Step 3 (THIRD): TweetWithVisibilityResults (or nested result.tweet wrapper).
		if node.Typename == "TweetWithVisibilityResults" || (!isJSONNull(node.Tweet) && node.Legacy == nil) {
			if hasNonEmptyRawJSON(node.LimActions) && visibilityLabel == "" {
				visibilityLabel = "受限可见"
			}
			if !isJSONNull(node.Tweet) {
				cur = bytes.TrimSpace(node.Tweet)
				continue
			}
			return nil
		}

		// Reached inner Tweet node.
		return c.parseInnerTweetNode(&node, visibilityLabel, depth)
	}
	return nil
}

func (c *Client) parseTweetPreviewDisplay(outer *rawTweetResultNode) *Post {
	if outer == nil || isJSONNull(outer.Tweet) {
		return &Post{
			Unavailable:       true,
			UnavailableReason: "该订阅者专属预览帖暂不可见",
			UnavailableKind:   site.ErrKindForbidden,
		}
	}
	var preview rawTweetResultNode
	if err := decodeJSONUseNumber(outer.Tweet, &preview); err != nil {
		return nil
	}
	id := strings.TrimSpace(preview.RestID)
	if id == "" && preview.Legacy != nil {
		id = strings.TrimSpace(preview.Legacy.IDStr)
	}
	if sf, err := ParseSnowflakeID(id); err == nil {
		id = sf.ID
	}
	if id == "" {
		return nil
	}

	var author AuthorSummary
	if preview.Core != nil && preview.Core.UserResults != nil {
		if parsedAuthor, _, _ := parseRawUserResult(preview.Core.UserResults.Result, c.allowLocalhost); parsedAuthor != nil {
			author = *parsedAuthor
		}
	}

	textRaw := preview.Text
	if textRaw == "" && preview.Legacy != nil {
		textRaw = preview.Legacy.FullText
	}
	createdAtRaw := strings.TrimSpace(preview.CreatedAt)
	if createdAtRaw == "" && preview.Legacy != nil {
		createdAtRaw = strings.TrimSpace(preview.Legacy.CreatedAt)
	}
	createdAt := parseXCreatedAt(createdAtRaw, id)
	urlEntities := collectURLEntities(preview.Entities, preview.Legacy)
	var mediaShortURLs []string
	if preview.Legacy != nil {
		var rawMedia []rawMediaEntity
		if preview.Legacy.ExtendedEntities != nil && len(preview.Legacy.ExtendedEntities.Media) > 0 {
			rawMedia = preview.Legacy.ExtendedEntities.Media
		} else if preview.Legacy.Entities != nil && len(preview.Legacy.Entities.Media) > 0 {
			rawMedia = preview.Legacy.Entities.Media
		}
		_, mediaShortURLs, _ = parseMediaEntities(rawMedia, c.allowLocalhost)
	}
	cleanText := hydrateTweetText(textRaw, id, urlEntities, mediaShortURLs)

	p := &Post{
		ID:               id,
		Author:           author,
		CreatedAt:        createdAt,
		CreatedAtRaw:     createdAtRaw,
		Text:             cleanText,
		TextRaw:          textRaw,
		IsPreviewDisplay: true,
		VisibilityLabel:  "订阅者专属预览",
		URLs:             urlEntities,
		CanonicalURL:     canonicalStatusURL(author.ScreenName, id),
	}
	p.RuleType = computeRuleType(p)
	return p
}

func (c *Client) parseInnerTweetNode(node *rawTweetResultNode, visibilityLabel string, depth int) *Post {
	if node == nil {
		return nil
	}
	leg := node.Legacy
	id := strings.TrimSpace(node.RestID)
	if id == "" && leg != nil {
		id = strings.TrimSpace(leg.IDStr)
	}
	if id == "" {
		return nil
	}
	if sf, err := ParseSnowflakeID(id); err == nil {
		id = sf.ID
	}

	var author AuthorSummary
	if node.Core != nil && node.Core.UserResults != nil {
		if parsedAuthor, _, _ := parseRawUserResult(node.Core.UserResults.Result, c.allowLocalhost); parsedAuthor != nil {
			author = *parsedAuthor
		}
	}
	if author.RestID == "" && leg != nil && leg.UserIDStr != "" {
		if norm, err := site.NormalizeUID(SiteID, leg.UserIDStr); err == nil {
			author.RestID = norm
		} else {
			author.RestID = strings.TrimSpace(leg.UserIDStr)
		}
	}

	var createdAtRaw string
	var fullTextRaw string
	if leg != nil {
		createdAtRaw = strings.TrimSpace(leg.CreatedAt)
		fullTextRaw = leg.FullText
	}
	if createdAtRaw == "" {
		createdAtRaw = strings.TrimSpace(node.CreatedAt)
	}
	if fullTextRaw == "" {
		fullTextRaw = node.Text
	}
	createdAt := parseXCreatedAt(createdAtRaw, id)

	// Recursive note_tweet full-text hydration (x.md §5.2 #3 — applies to main, retweeted, and quoted!).
	isLongText := false
	var noteEntitySet *rawEntitiesSet
	var noteMedia *rawNoteTweetMedia
	if node.NoteTweet != nil && node.NoteTweet.NoteTweetResults != nil && node.NoteTweet.NoteTweetResults.Result != nil {
		nr := node.NoteTweet.NoteTweetResults.Result
		if strings.TrimSpace(nr.Text) != "" {
			fullTextRaw = nr.Text
			isLongText = true
			noteEntitySet = nr.EntitySet
		}
		noteMedia = nr.Media
	}

	// Collect media items from extended_entities.media (fallback entities.media),
	// then merge any note_tweet entity_set.media and media.inline_media entries
	// not already present in legacy media while preserving order.
	var rawMedia []rawMediaEntity
	if leg != nil {
		if leg.ExtendedEntities != nil && len(leg.ExtendedEntities.Media) > 0 {
			rawMedia = append(rawMedia, leg.ExtendedEntities.Media...)
		} else if leg.Entities != nil && len(leg.Entities.Media) > 0 {
			rawMedia = append(rawMedia, leg.Entities.Media...)
		}
	}
	rawMedia = mergeNoteTweetMediaEntities(rawMedia, noteEntitySet, noteMedia)
	mediaItems, mediaShortURLs, hasHLSOnly := parseMediaEntities(rawMedia, c.allowLocalhost)

	// Collect URL entities (note_tweet entity_set prioritized, merged with legacy entities).
	urlEntities := collectURLEntities(noteEntitySet, leg)
	cleanText := hydrateTweetText(fullTextRaw, id, urlEntities, mediaShortURLs)

	// Edit history (x.md §5.5).
	editIDs := extractEditTweetIDs(node.EditCtrl)
	isEdited := len(editIDs) > 1

	post := &Post{
		ID:              id,
		Author:          author,
		CreatedAt:       createdAt,
		CreatedAtRaw:    createdAtRaw,
		Text:            cleanText,
		TextRaw:         fullTextRaw,
		IsLongText:      isLongText,
		VisibilityLabel: visibilityLabel,
		EditTweetIDs:    editIDs,
		IsEdited:        isEdited,
		Media:           mediaItems,
		HasHLSOnlyVideo: hasHLSOnly,
		URLs:            urlEntities,
		CanonicalURL:    canonicalStatusURL(author.ScreenName, id),
	}

	if leg != nil {
		post.ConversationID = strings.TrimSpace(leg.ConversationIDStr)
		post.InReplyToStatusID = strings.TrimSpace(leg.InReplyToStatusID)
		post.InReplyToUserID = strings.TrimSpace(leg.InReplyToUserID)
		post.InReplyToScreenName = strings.TrimSpace(leg.InReplyToScreenName)
		if leg.SelfThread != nil {
			post.SelfThreadID = strings.TrimSpace(leg.SelfThread.IDStr)
		}
		post.PossiblySensitive = leg.PossiblySensitive
		if len(leg.WithheldInCountries) > 0 {
			post.WithheldInCountries = append([]string(nil), leg.WithheldInCountries...)
			if post.VisibilityLabel == "" {
				post.VisibilityLabel = "部分地区受限"
			}
		}
		post.Stats = PostStats{
			ReplyCount:    parseJSONInt64(leg.ReplyCount),
			RetweetCount:  parseJSONInt64(leg.RetweetCount),
			LikeCount:     parseJSONInt64(leg.FavoriteCount),
			QuoteCount:    parseJSONInt64(leg.QuoteCount),
			BookmarkCount: parseJSONInt64(leg.BookmarkCount),
		}
	}
	if node.Views != nil {
		post.Stats.ViewCount = parseJSONInt64(node.Views.Count)
	}

	// Parse Retweeted status recursively (graceful degradation when origin unavailable/tombstone/empty!).
	if leg != nil && leg.RetweetedStatusRes != nil {
		post.IsRetweet = true
		rt := c.parseTweetResult(leg.RetweetedStatusRes.Result, depth+1)
		if rt == nil {
			post.OriginUnavailable = true
			post.OriginUnavailableReason = "原帖已被删除或不可见"
		} else if rt.Unavailable {
			post.Retweeted = rt
			post.OriginUnavailable = true
			post.OriginUnavailableReason = firstNonEmpty(rt.UnavailableReason, "原帖已被删除或不可见")
		} else {
			post.Retweeted = rt
			if rt.HasHLSOnlyVideo {
				post.HasHLSOnlyVideo = true
			}
		}
	}

	// Parse Quoted status recursively (graceful degradation when origin unavailable/tombstone/empty!).
	// On a pure retweet of a quote tweet, X GraphQL mirrors legacy.is_quote_status=true on
	// the outer RT wrapper while placing quoted_status_result only on the inner
	// retweeted_status_result. Ignore that mirrored flag on the outer RT wrapper so it never
	// marks the healthy Retweeted post as IsQuote / OriginUnavailable.
	hasQuotedWrap := node.QuotedRes != nil
	if hasQuotedWrap || (leg != nil && leg.IsQuoteStatus && !(post.IsRetweet && post.Retweeted != nil)) {
		post.IsQuote = true
		if hasQuotedWrap {
			qt := c.parseTweetResult(node.QuotedRes.Result, depth+1)
			if qt == nil {
				post.OriginUnavailable = true
				post.OriginUnavailableReason = "引用的原帖已被删除或不可见"
			} else if qt.Unavailable {
				// A tombstone carries no rest_id; the quoting post still names it.
				if ref := quotedRefFromNode(node, leg); ref != nil && qt.ID == "" {
					qt.ID = ref.ID
					qt.Author.ScreenName = firstNonEmpty(qt.Author.ScreenName, ref.ScreenName)
					qt.CanonicalURL = firstNonEmpty(qt.CanonicalURL, ref.URL)
				}
				post.Quoted = qt
				post.OriginUnavailable = true
				post.OriginUnavailableReason = firstNonEmpty(qt.UnavailableReason, "引用的原帖已被删除或不可见")
			} else {
				post.Quoted = qt
				if qt.HasHLSOnlyVideo {
					post.HasHLSOnlyVideo = true
				}
			}
		} else if ref := quotedRefFromNode(node, leg); ref != nil && !post.IsRetweet {
			// The response named the quoted post but left out its body.
			post.QuotedRef = ref
		} else {
			post.OriginUnavailable = true
			post.OriginUnavailableReason = "引用的原帖已被删除或不可见"
		}
	}

	// Parse full X Articles rich content when available (DEC-093); otherwise fall back
	// to degraded summary card for article stubs, polls, broadcasts/Spaces, and URL cards.
	post.Article = parseArticle(node.Article, post.CanonicalURL, c.allowLocalhost)
	if post.Article != nil {
		for _, av := range post.Article.Videos {
			if av.HLSOnly {
				post.HasHLSOnlyVideo = true
				break
			}
		}
	}
	var cardArticle *rawArticleWrap
	if post.Article == nil || !post.Article.HasFullContent() {
		cardArticle = node.Article
	}
	var cardMedia []MediaItem
	var cardHasHLS bool
	post.Poll, post.Card, cardMedia, cardHasHLS = parseDegradedCardAndPoll(cardArticle, node.Card, post.CanonicalURL, urlEntities, c.allowLocalhost)
	if len(cardMedia) > 0 {
		post.Media = appendDedupMediaItems(post.Media, cardMedia)
	}
	if cardHasHLS {
		post.HasHLSOnlyVideo = true
	}

	post.RuleType = computeRuleType(post)
	return post
}

// ClassifyTweetUnavailableReason maps every documented TweetUnavailable.reason value (x.md §5.5)
// to a single-target site.ErrKind (forbidden or unavailable, NEVER auth_required or circuit-break).
func ClassifyTweetUnavailableReason(reason string) (errKind string, message string) {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "protected":
		return site.ErrKindForbidden, "该账号受保护，无权查看这条帖子"
	case "blocked":
		return site.ErrKindForbidden, "当前账号被作者拉黑，无法查看这条帖子"
	case "countrywithheld", "country_withheld", "withheld":
		return site.ErrKindUnavailable, "该帖子因地区限制暂不可见"
	case "bouncedeleted", "bounce_deleted", "deleted":
		return site.ErrKindUnavailable, "该帖子已被删除"
	case "suspended":
		return site.ErrKindUnavailable, "该帖子作者账号已被封禁"
	case "nsfwloggedout", "nsfw_logged_out":
		return site.ErrKindForbidden, "该帖子包含敏感内容，需要登录查看"
	case "nsfwviewerhasnostatedage", "nsfw_viewer_has_no_stated_age":
		return site.ErrKindForbidden, "该帖子有年龄限制，请在浏览器中设置账号出生日期"
	case "offboarded":
		return site.ErrKindUnavailable, "该帖子作者账号已注销"
	default:
		return site.ErrKindUnavailable, "该帖子暂不可见"
	}
}

// quotedRefFromNode identifies the quoted post when a tweet flags a quote
// without quoted_status_result, from quotedRefResult, quoted_status_id_str or
// the quoted permalink. It returns nil when no valid status ID is known.
func quotedRefFromNode(node *rawTweetResultNode, leg *rawTweetLegacy) *QuotedRef {
	var id, handle string
	if node != nil && node.QuotedRef != nil && node.QuotedRef.Result != nil {
		id = strings.TrimSpace(node.QuotedRef.Result.RestID)
	}
	if leg != nil {
		if id == "" {
			id = strings.TrimSpace(leg.QuotedStatusIDStr)
		}
		if leg.QuotedStatusPermalink != nil {
			permHandle, permID := quotedPermalinkParts(leg.QuotedStatusPermalink.Expanded)
			if id == "" {
				id = permID
			}
			if permID != "" && permID == id {
				handle = permHandle
			}
		}
	}
	sf, err := ParseSnowflakeID(id)
	if err != nil {
		return nil
	}
	return &QuotedRef{
		ID:         sf.ID,
		ScreenName: handle,
		URL:        canonicalStatusURL(handle, sf.ID),
	}
}

// StatusIDFromURL returns the status ID of an X post URL of the form
// /<handle>/status/<id>, or "" when raw is not one.
func StatusIDFromURL(raw string) string {
	_, id := quotedPermalinkParts(raw)
	return id
}

// quotedPermalinkParts reads the handle and status ID from an X status URL of
// the form /<handle>/status/<id>; either part is empty when absent or invalid.
func quotedPermalinkParts(raw string) (handle, statusID string) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !allowedXMainHosts[strings.ToLower(u.Hostname())] {
		return "", ""
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segs) < 3 || !strings.EqualFold(segs[1], "status") {
		return "", ""
	}
	sf, err := ParseSnowflakeID(segs[2])
	if err != nil {
		return "", ""
	}
	if reValidXScreenName.MatchString(segs[0]) && !strings.EqualFold(segs[0], "i") {
		handle = segs[0]
	}
	return handle, sf.ID
}

func classifyTombstoneKind(text string) string {
	lower := strings.ToLower(text)
	if containsAny(lower,
		"protected",
		"blocked",
		"not authorized",
		"age-restricted",
		"limits who can view",
		"only people who",
		"subscriber",
		"受保护",
		"拉黑",
		"无权查看",
		"年龄限制",
		"订阅者专属",
	) {
		return site.ErrKindForbidden
	}
	return site.ErrKindUnavailable
}

func classifyXTombstoneAccountKind(text, unavailableKind string) site.AccountTombstoneKind {
	if unavailableKind == site.ErrKindForbidden {
		return site.AccountTombstonePrivateOrUnavailable
	}
	lower := strings.ToLower(text)
	if containsAny(lower,
		"deleted",
		"no longer exists",
		"no longer available",
		"offboarded",
		"已被删除",
		"已注销",
	) {
		return site.AccountTombstoneDeleted
	}
	return site.AccountTombstonePrivateOrUnavailable
}

// computeRuleType classifies X posts for subscription auto-cache tags (DEC-091):
//   - pure retweet -> "forward" (cached only when cache_forward is enabled; skipped by full_cache)
//   - quote post (self-quote or quoting others) -> classified by the author's own media
//     ("video" / "draw" / "word") because the author wrote original commentary/media
//   - single non-GIF video -> "video"
//   - any photo, GIF, or mixed multi-item media -> "draw"
//   - otherwise (text, poll, URL card, article card, live/Spaces card) -> "word"
func computeRuleType(p *Post) string {
	if p == nil {
		return RuleTypeWord
	}
	if p.IsRetweet {
		return RuleTypeForward
	}
	if len(p.Media) == 1 && p.Media[0].Kind == MediaKindVideo && !p.Media[0].GIF {
		return RuleTypeVideo
	}
	if len(p.Media) > 0 {
		return RuleTypeDraw
	}
	if p.Article != nil && (p.Article.Cover != nil || len(p.Article.Images) > 0) {
		return RuleTypeDraw
	}
	return RuleTypeWord
}

// ---------- Media Extraction (Photo orig/large, GIF MP4, Video Bitrate & HLS-Only) ----------

func mergeNoteTweetMediaEntities(base []rawMediaEntity, noteSet *rawEntitiesSet, noteMedia *rawNoteTweetMedia) []rawMediaEntity {
	if (noteSet == nil || len(noteSet.Media) == 0) && (noteMedia == nil || len(noteMedia.InlineMedia) == 0) {
		return base
	}
	out := make([]rawMediaEntity, 0, len(base))
	seenKey := make(map[string]bool)
	seenID := make(map[string]bool)
	seenURL := make(map[string]bool)

	recordSeen := func(rm rawMediaEntity) {
		if mk := strings.TrimSpace(rm.MediaKey); mk != "" {
			seenKey[mk] = true
		}
		if id := strings.TrimSpace(rm.IDStr); id != "" {
			seenID[id] = true
		}
		if u := strings.TrimSpace(rm.MediaURLHTTPS); u != "" {
			seenURL[u] = true
		}
	}
	isDup := func(rm rawMediaEntity) bool {
		if mk := strings.TrimSpace(rm.MediaKey); mk != "" && seenKey[mk] {
			return true
		}
		if id := strings.TrimSpace(rm.IDStr); id != "" && seenID[id] {
			return true
		}
		if u := strings.TrimSpace(rm.MediaURLHTTPS); u != "" && seenURL[u] {
			return true
		}
		return false
	}

	for _, rm := range base {
		recordSeen(rm)
		out = append(out, rm)
	}
	if noteSet != nil {
		for _, rm := range noteSet.Media {
			if strings.TrimSpace(rm.MediaURLHTTPS) == "" && (rm.VideoInfo == nil || len(rm.VideoInfo.Variants) == 0) {
				continue
			}
			if isDup(rm) {
				continue
			}
			recordSeen(rm)
			out = append(out, rm)
		}
	}
	if noteMedia != nil {
		for _, im := range noteMedia.InlineMedia {
			rm := convertNoteTweetInlineMedia(im)
			if rm == nil {
				continue
			}
			if isDup(*rm) {
				continue
			}
			recordSeen(*rm)
			out = append(out, *rm)
		}
	}
	return out
}

func convertNoteTweetInlineMedia(im rawNoteTweetInlineMedia) *rawMediaEntity {
	idStr := firstNonEmpty(strings.TrimSpace(im.IDStr), parseJSONScalarString(im.MediaID))
	mediaKey := strings.TrimSpace(im.MediaKey)
	mediaURL := strings.TrimSpace(im.MediaURLHTTPS)
	mType := strings.TrimSpace(im.Type)
	origInfo := im.OriginalInfo
	videoInfo := im.VideoInfo
	avail := im.ExtMediaAvailability

	if im.MediaInfo != nil {
		mi := im.MediaInfo
		if mediaURL == "" {
			previewURL := ""
			if mi.PreviewImage != nil {
				previewURL = strings.TrimSpace(mi.PreviewImage.OriginalImgURL)
			}
			mediaURL = firstNonEmpty(strings.TrimSpace(mi.OriginalImgURL), previewURL, strings.TrimSpace(mi.PosterImageURL), strings.TrimSpace(mi.MediaURLHTTPS))
		}
		if origInfo == nil {
			wRaw, hRaw := mi.OriginalImgWidth, mi.OriginalImgHeight
			if len(bytes.TrimSpace(wRaw)) == 0 && mi.PreviewImage != nil {
				wRaw, hRaw = mi.PreviewImage.OriginalImgWidth, mi.PreviewImage.OriginalImgHeight
			}
			if len(bytes.TrimSpace(wRaw)) > 0 || len(bytes.TrimSpace(hRaw)) > 0 {
				origInfo = &rawMediaOriginalInfo{Width: wRaw, Height: hRaw}
			}
		}
		if videoInfo == nil {
			if mi.VideoInfo != nil {
				videoInfo = mi.VideoInfo
			} else if len(mi.Variants) > 0 {
				videoInfo = &rawVideoInfo{
					DurationMillis: mi.DurationMillis,
					AspectRatio:    mi.AspectRatio,
					Variants:       mi.Variants,
				}
			}
		}
		if avail == nil && mi.ExtMediaAvailability != nil {
			avail = mi.ExtMediaAvailability
		}
		if mType == "" {
			lt := strings.ToLower(strings.TrimSpace(mi.Typename))
			switch {
			case lt == "apigif" || strings.Contains(lt, "gif"):
				mType = "animated_gif"
			case lt == "apivideo" || strings.Contains(lt, "video") || videoInfo != nil:
				mType = "video"
			case mediaURL != "":
				mType = "photo"
			}
		}
	}

	if mType == "" {
		if videoInfo != nil {
			mType = "video"
		} else if mediaURL != "" {
			mType = "photo"
		}
	}
	// Pure index/media_id references without inline URL/variants/availability have
	// no extra media payload beyond legacy.extended_entities.media.
	if mediaURL == "" && (videoInfo == nil || len(videoInfo.Variants) == 0) && avail == nil {
		return nil
	}
	if mediaKey == "" && idStr != "" {
		switch strings.ToLower(mType) {
		case "video":
			mediaKey = "7_" + idStr
		case "animated_gif":
			mediaKey = "16_" + idStr
		default:
			mediaKey = "3_" + idStr
		}
	}
	return &rawMediaEntity{
		IDStr:                idStr,
		MediaKey:             mediaKey,
		Type:                 mType,
		URL:                  strings.TrimSpace(im.URL),
		MediaURLHTTPS:        mediaURL,
		ExtAltText:           strings.TrimSpace(im.ExtAltText),
		OriginalInfo:         origInfo,
		Sizes:                im.Sizes,
		VideoInfo:            videoInfo,
		ExtMediaAvailability: avail,
	}
}

func appendDedupMediaItems(base []MediaItem, extra []MediaItem) []MediaItem {
	if len(extra) == 0 {
		return base
	}
	out := make([]MediaItem, 0, len(base)+len(extra))
	seenKey := make(map[string]bool)
	seenImg := make(map[string]bool)
	seenVid := make(map[string]bool)
	record := func(m MediaItem) {
		if mk := strings.TrimSpace(m.MediaKey); mk != "" {
			seenKey[mk] = true
		}
		if u := strings.TrimSpace(m.ImageURL); u != "" {
			seenImg[u] = true
		}
		if u := strings.TrimSpace(m.VideoURL); u != "" {
			seenVid[u] = true
		}
	}
	for _, m := range base {
		record(m)
		m.Index = len(out) + 1
		out = append(out, m)
	}
	for _, m := range extra {
		if mk := strings.TrimSpace(m.MediaKey); mk != "" && seenKey[mk] {
			continue
		}
		if u := strings.TrimSpace(m.VideoURL); u != "" && seenVid[u] {
			continue
		}
		if u := strings.TrimSpace(m.ImageURL); u != "" && m.Kind == MediaKindPhoto && seenImg[u] {
			continue
		}
		record(m)
		m.Index = len(out) + 1
		out = append(out, m)
	}
	return out
}

func classifyXMediaAvailability(avail *rawMediaAvailability) (unavailable bool, reason string) {
	if avail == nil {
		return false, ""
	}
	if !strings.EqualFold(strings.TrimSpace(avail.Status), "unavailable") {
		return false, ""
	}
	switch strings.ToLower(strings.TrimSpace(avail.Reason)) {
	case "dmcaed", "copyright", "copyrightviolation", "copyright_violation":
		return true, "该媒体因版权限制暂不可用"
	case "geoblocked", "countrywithheld", "country_withheld", "withheld", "mediawithheld", "media_withheld":
		return true, "该媒体因地区限制暂不可用"
	case "deleted", "bouncedeleted", "bounce_deleted":
		return true, "该媒体已被删除"
	case "nsfwloggedout", "nsfw_logged_out", "nsfwviewerhasnostatedage", "nsfw_viewer_has_no_stated_age", "nsfw":
		return true, "该媒体因敏感或年龄限制暂不可用"
	default:
		return true, "该媒体暂不可用"
	}
}

func parseMediaEntities(raw []rawMediaEntity, allowLocalhost bool) (items []MediaItem, shortURLs []string, hasHLSOnly bool) {
	if len(raw) == 0 {
		return nil, nil, false
	}
	items = make([]MediaItem, 0, len(raw))
	shortURLSet := make(map[string]bool)

	for _, rm := range raw {
		if u := strings.TrimSpace(rm.URL); u != "" && !shortURLSet[u] {
			shortURLSet[u] = true
			shortURLs = append(shortURLs, u)
		}

		width, height := extractMediaDimensions(&rm)
		// Only the original (name=orig) is cached for /media/ photos. name=large and
		// bare /media/ URLs are recompressed copies; non-/media/ thumbs keep their
		// original path intact (user request 2026-11-24).
		origImg, _ := buildPhotoURLs(rm.MediaURLHTTPS, allowLocalhost)
		var fallbackImgs []string
		unavail, unavailReason := classifyXMediaAvailability(rm.ExtMediaAvailability)

		item := MediaItem{
			Index:             len(items) + 1,
			MediaKey:          strings.TrimSpace(rm.MediaKey),
			Width:             width,
			Height:            height,
			AltText:           strings.TrimSpace(rm.ExtAltText),
			PublicPreviewURL:  SafePublicImageURL(origImg),
			ImageURL:          origImg,
			FallbackImageURLs: fallbackImgs,
			Unavailable:       unavail,
			UnavailableReason: unavailReason,
		}

		switch strings.ToLower(strings.TrimSpace(rm.Type)) {
		case "photo":
			item.Kind = MediaKindPhoto

		case "animated_gif":
			item.Kind = MediaKindGIF
			item.GIF = true
			populateVideoVariants(&item, rm.VideoInfo, allowLocalhost)
			if item.HLSOnly {
				hasHLSOnly = true
			}

		case "video":
			item.Kind = MediaKindVideo
			populateVideoVariants(&item, rm.VideoInfo, allowLocalhost)
			if item.HLSOnly {
				hasHLSOnly = true
			}

		default:
			item.Kind = MediaKindPhoto
		}

		items = append(items, item)
	}
	return items, shortURLs, hasHLSOnly
}

func extractMediaDimensions(rm *rawMediaEntity) (int, int) {
	if rm == nil {
		return 0, 0
	}
	if rm.OriginalInfo != nil {
		w := int(parseJSONInt64(rm.OriginalInfo.Width))
		h := int(parseJSONInt64(rm.OriginalInfo.Height))
		if w > 0 && h > 0 {
			return w, h
		}
	}
	if rm.Sizes != nil && rm.Sizes.Large != nil {
		w := int(parseJSONInt64(rm.Sizes.Large.W))
		h := int(parseJSONInt64(rm.Sizes.Large.H))
		if w > 0 && h > 0 {
			return w, h
		}
	}
	return 0, 0
}

// ParseVideoCodecFromURL extracts the normalized video codec ("avc", "hevc", "av1", "vp9")
// from an X video variant URL path (e.g. /vid/avc1/, /vid/hevc/, /vid/av01/).
// Returns "" when the URL carries no codec hint so container inspection wins.
func ParseVideoCodecFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	for _, seg := range strings.Split(strings.ToLower(u.Path), "/") {
		switch seg {
		case "avc1", "avc", "h264":
			return "avc"
		case "hevc", "hvc1", "hev1", "h265":
			return "hevc"
		case "av01", "av1":
			return "av1"
		case "vp09", "vp9":
			return "vp9"
		}
	}
	return ""
}

func populateVideoVariants(item *MediaItem, vi *rawVideoInfo, allowLocalhost bool) {
	if item == nil || vi == nil {
		return
	}
	ms := parseJSONInt64(vi.DurationMillis)
	if ms > 0 {
		item.DurationMS = ms
		sec := int(math.Round(float64(ms) / 1000.0))
		if sec < 1 {
			sec = 1
		}
		item.DurationSec = sec
	}

	type mp4Cand struct {
		variant VideoVariant
		order   int
	}
	var mp4s []mp4Cand
	var hlsURL string

	for idx, rv := range vi.Variants {
		u := normalizeXMediaURL(rv.URL, allowLocalhost)
		if u == "" {
			continue
		}
		ct := strings.TrimSpace(rv.ContentType)
		bitrate := parseJSONInt64(rv.Bitrate)
		w, h := parseVideoDimensionsFromURL(u)
		codec := ParseVideoCodecFromURL(u)

		v := VideoVariant{
			ContentType: ct,
			Bitrate:     bitrate,
			Width:       w,
			Height:      h,
			Codec:       codec,
			URL:         u,
		}
		item.Variants = append(item.Variants, v)

		lowerCT := strings.ToLower(ct)
		switch {
		case lowerCT == "video/mp4":
			mp4s = append(mp4s, mp4Cand{variant: v, order: idx})
		case lowerCT == "application/x-mpegurl" || strings.Contains(strings.ToLower(u), ".m3u8"):
			if hlsURL == "" {
				hlsURL = u
			}
		}
	}

	if len(mp4s) > 0 {
		// Separate variants with known /WxH/ dimensions from dimensionless variants so
		// a single dimensionless variant never flips the dimensioned list to bitrate-first
		// (preventing a high-bitrate lower-res AVC stream from beating a lower-bitrate
		// higher-res HEVC/AV1 stream).
		var withDims, noDims []mp4Cand
		allDimsHaveBitrate := true
		var maxDimBitrate int64
		for _, c := range mp4s {
			if c.variant.Width > 0 && c.variant.Height > 0 {
				withDims = append(withDims, c)
				if c.variant.Bitrate <= 0 {
					allDimsHaveBitrate = false
				} else if c.variant.Bitrate > maxDimBitrate {
					maxDimBitrate = c.variant.Bitrate
				}
			} else {
				noDims = append(noDims, c)
			}
		}

		// Dimensioned variants are ALWAYS strictly totally ordered by pixel area desc,
		// then nominal bitrate desc, then original order asc.
		sort.SliceStable(withDims, func(i, j int) bool {
			areaI := int64(withDims[i].variant.Width) * int64(withDims[i].variant.Height)
			areaJ := int64(withDims[j].variant.Width) * int64(withDims[j].variant.Height)
			if areaI != areaJ {
				return areaI > areaJ
			}
			if withDims[i].variant.Bitrate != withDims[j].variant.Bitrate {
				return withDims[i].variant.Bitrate > withDims[j].variant.Bitrate
			}
			return withDims[i].order < withDims[j].order
		})
		// Dimensionless variants are strictly totally ordered by nominal bitrate desc,
		// then original order asc.
		sort.SliceStable(noDims, func(i, j int) bool {
			if noDims[i].variant.Bitrate != noDims[j].variant.Bitrate {
				return noDims[i].variant.Bitrate > noDims[j].variant.Bitrate
			}
			return noDims[i].order < noDims[j].order
		})

		var best VideoVariant
		switch {
		case len(withDims) == 0:
			best = noDims[0].variant
		case len(noDims) == 0:
			best = withDims[0].variant
		default:
			// A dimensionless variant beats dimensioned variants ONLY when every
			// dimensioned variant declares a positive bitrate (so no bitrate-less
			// higher-res stream is shadowed) AND the top dimensionless variant's
			// bitrate strictly exceeds every dimensioned variant's bitrate.
			if allDimsHaveBitrate && noDims[0].variant.Bitrate > maxDimBitrate {
				best = noDims[0].variant
			} else {
				best = withDims[0].variant
			}
		}
		item.VideoURL = best.URL
		item.VideoBitrate = best.Bitrate
		item.VideoCodec = best.Codec
		if best.Width > 0 && best.Height > 0 {
			item.Width = best.Width
			item.Height = best.Height
		}
		// Never populate VideoFallbackURLs with lower-bitrate/lower-resolution variants:
		// downloadRange treats candidate URLs as byte-identical mirrors, so rotating to
		// another variant silently downgrades quality and corrupts Range/item.json state.
		item.VideoFallbackURLs = nil
	} else if hlsURL != "" {
		item.HLSOnly = true
		item.HLSOnlyNotice = HLSOnlyNoticeText
		item.HLSURL = hlsURL
	}
}

func parseVideoDimensionsFromURL(rawURL string) (int, int) {
	m := reVideoDimInURL.FindStringSubmatch(rawURL)
	if len(m) != 3 {
		return 0, 0
	}
	w, err1 := strconv.Atoi(m[1])
	h, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0
	}
	return w, h
}

// buildPhotoURLs normalizes pbs.twimg.com/media/ image URLs to ?format=<ext>&name=orig
// (primary) and ?format=<ext>&name=large (secondary) per x.md §5.4 #1.
// Non-/media/ paths (such as /ext_tw_video_thumb/, /amplify_video_thumb/,
// /tweet_video_thumb/, /card_img/) are returned untouched so their original file
// extension and CDN path parameters are never corrupted.
func buildPhotoURLs(rawURL string, allowLocalhost bool) (origURL, largeURL string) {
	norm := normalizeXMediaURL(rawURL, allowLocalhost)
	if norm == "" {
		return "", ""
	}
	u, err := url.Parse(norm)
	if err != nil || u.Host == "" {
		return norm, norm
	}
	host := strings.ToLower(u.Hostname())
	isMediaHost := host == "pbs.twimg.com" || (allowLocalhost && site.IsLoopbackHost(host))
	if !isMediaHost || !strings.HasPrefix(u.Path, "/media/") {
		return norm, norm
	}

	// Strip legacy Twitter size suffix like ":large", ":orig", ":small".
	p := u.Path
	if colon := strings.LastIndexByte(p, ':'); colon > strings.LastIndexByte(p, '/') {
		p = p[:colon]
	}

	q := u.Query()
	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format == "" {
		if dot := strings.LastIndexByte(p, '.'); dot > strings.LastIndexByte(p, '/') {
			ext := strings.ToLower(p[dot+1:])
			switch ext {
			case "jpg", "jpeg":
				format = "jpg"
				p = p[:dot]
			case "png":
				format = "png"
				p = p[:dot]
			case "webp":
				format = "webp"
				p = p[:dot]
			}
		}
	} else if format == "jpeg" {
		format = "jpg"
	}

	makeWithSize := func(size string) string {
		cp := *u
		cp.Path = p
		nq := cp.Query()
		if format != "" {
			nq.Set("format", format)
		}
		nq.Set("name", size)
		cp.RawQuery = nq.Encode()
		return cp.String()
	}

	return makeWithSize("orig"), makeWithSize("large")
}

// upgradeAvatarURL replaces _normal. with _400x400. on profile_image_url_https per x.md §5.4 #1.
func upgradeAvatarURL(raw string, allowLocalhost bool) string {
	norm := normalizeXMediaURL(raw, allowLocalhost)
	if norm == "" {
		return ""
	}
	if strings.Contains(norm, "_normal.") {
		return strings.Replace(norm, "_normal.", "_400x400.", 1)
	}
	return norm
}

// ---------- Text Hydration & Entities ----------

func collectURLEntities(noteSet *rawEntitiesSet, leg *rawTweetLegacy) []URLEntity {
	seen := make(map[string]bool)
	indexByShort := make(map[string]int)
	var out []URLEntity

	addOne := func(shortU, expU, unwoundU, dispU string) {
		shortU = strings.TrimSpace(shortU)
		expU = normalizeEntityExpandedURL(expU)
		unwoundU = normalizeEntityExpandedURL(unwoundU)
		dispU = strings.TrimSpace(unescapeXDisplayURL(dispU))
		if unwoundU != "" && (expU == "" || isTCoURL(expU)) {
			expU = unwoundU
		}
		if expU == "" && dispU != "" {
			expU = recoverURLFromCompleteDisplay(dispU)
		}
		if shortU == "" && expU == "" {
			return
		}
		shortKey := canonicalTCoLookupKey(shortU)
		if shortKey != "" {
			if idx, exists := indexByShort[shortKey]; exists {
				if out[idx].ExpandedURL == "" && expU != "" {
					out[idx].ExpandedURL = expU
				} else if isTCoURL(out[idx].ExpandedURL) && expU != "" && !isTCoURL(expU) {
					out[idx].ExpandedURL = expU
				}
				if out[idx].DisplayURL == "" && dispU != "" {
					out[idx].DisplayURL = dispU
				}
				if out[idx].ExpandedURL == expU || expU == "" {
					return
				}
			}
		}
		key := strings.ToLower(shortU) + "|" + expU
		if seen[key] {
			return
		}
		seen[key] = true
		if shortKey != "" {
			if _, exists := indexByShort[shortKey]; !exists {
				indexByShort[shortKey] = len(out)
			}
		}
		out = append(out, URLEntity{
			ShortURL:    shortU,
			ExpandedURL: expU,
			DisplayURL:  dispU,
		})
	}
	add := func(list []rawURLEntity) {
		for _, item := range list {
			unwound := item.UnwoundURL
			if unwound == "" && item.Unwound != nil {
				unwound = item.Unwound.URL
			}
			addOne(item.URL, item.ExpandedURL, unwound, item.DisplayURL)
		}
	}
	if noteSet != nil {
		add(noteSet.URLs)
	}
	if leg != nil && leg.Entities != nil {
		add(leg.Entities.URLs)
	}
	if leg != nil && leg.QuotedStatusPermalink != nil {
		addOne(leg.QuotedStatusPermalink.URL, leg.QuotedStatusPermalink.Expanded, "", leg.QuotedStatusPermalink.Display)
	}
	return out
}

func normalizeEntityExpandedURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "//") {
		s = "https:" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || strings.TrimSpace(u.Hostname()) == "" {
		return s
	}
	if strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https") {
		u.Scheme = strings.ToLower(u.Scheme)
		return u.String()
	}
	return s
}

func isTCoURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Hostname(), "t.co")
}

func canonicalTCoLookupKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || !strings.EqualFold(u.Hostname(), "t.co") {
		return ""
	}
	p := strings.TrimRight(u.Path, "/")
	if p == "" {
		return ""
	}
	return "t.co" + p
}

func sameShortURL(a, b string) bool {
	sa := strings.TrimSpace(a)
	sb := strings.TrimSpace(b)
	if sa == "" || sb == "" {
		return false
	}
	if sa == sb {
		return true
	}
	ka := canonicalTCoLookupKey(sa)
	if ka != "" && ka == canonicalTCoLookupKey(sb) {
		return true
	}
	return strings.EqualFold(sa, sb)
}

func recoverURLFromCompleteDisplay(disp string) string {
	d := strings.TrimSpace(disp)
	if d == "" || strings.Contains(d, "…") || strings.HasSuffix(d, "...") {
		return ""
	}
	for _, r := range d {
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || r == '\\' {
			return ""
		}
	}
	cand := d
	lower := strings.ToLower(d)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		if !strings.Contains(d, ".") || strings.HasPrefix(d, ".") || strings.HasPrefix(d, "/") {
			return ""
		}
		cand = "https://" + d
	}
	u, err := url.Parse(cand)
	if err != nil || u.Host == "" || strings.TrimSpace(u.Hostname()) == "" || u.User != nil {
		return ""
	}
	if strings.EqualFold(u.Hostname(), "pic.x.com") || strings.EqualFold(u.Hostname(), "pic.twitter.com") {
		return ""
	}
	return SafePublicWebURL(cand)
}

type shortURLReplacement struct {
	needle      string
	replacement string
	tcoKey      string
}

func isShortURLBoundaryByte(b byte) bool {
	return !((b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '-')
}

// asciiLower lowercases only ASCII bytes 'A'..'Z' -> 'a'..'z', leaving every
// non-ASCII UTF-8 byte untouched so len(asciiLower(s)) == len(s) always holds
// and byte offsets computed on the lowered string can safely slice s.
func asciiLower(s string) string {
	hasUpper := false
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			hasUpper = true
			break
		}
	}
	if !hasUpper {
		return s
	}
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func findNextShortURLMatch(s, lower string, from int, reps []shortURLReplacement) (start, end int, replacement string, ok bool) {
	bestStart := -1
	bestEnd := -1
	bestRep := ""
	if len(lower) != len(s) {
		lower = asciiLower(s)
	}
	for _, rep := range reps {
		var variants []string
		if rep.tcoKey != "" {
			variants = []string{"https://" + rep.tcoKey, "http://" + rep.tcoKey}
		} else if rep.needle != "" {
			variants = []string{rep.needle}
		}
		for _, v := range variants {
			if v == "" {
				continue
			}
			lv := asciiLower(v)
			search := from
			for search <= len(s)-len(v) {
				rel := strings.Index(lower[search:], lv)
				if rel < 0 {
					break
				}
				idx := search + rel
				candEnd := idx + len(v)
				// For t.co paths, preserve exact path case so /AbCd does not collide with /abcd,
				// while allowing http/https scheme and host case insensitivity.
				if rep.tcoKey != "" {
					schemeLen := len("https://")
					if strings.HasPrefix(lv, "http://") {
						schemeLen = len("http://")
					}
					pathPart := rep.tcoKey[len("t.co"):]
					if s[idx+schemeLen+len("t.co"):candEnd] != pathPart {
						search = idx + 1
						continue
					}
				}
				if candEnd < len(s) && !isShortURLBoundaryByte(s[candEnd]) {
					search = idx + 1
					continue
				}
				if bestStart < 0 || idx < bestStart || (idx == bestStart && candEnd > bestEnd) {
					bestStart = idx
					bestEnd = candEnd
					bestRep = rep.replacement
				}
				break
			}
		}
	}
	if bestStart < 0 {
		return 0, 0, "", false
	}
	return bestStart, bestEnd, bestRep, true
}

func hydrateTweetText(rawText, selfID string, urls []URLEntity, mediaShortURLs []string) string {
	var reps []shortURLReplacement
	addRep := func(shortU, replacement string) {
		shortU = strings.TrimSpace(shortU)
		if shortU == "" {
			return
		}
		reps = append(reps, shortURLReplacement{
			needle:      shortU,
			replacement: replacement,
			tcoKey:      canonicalTCoLookupKey(shortU),
		})
	}

	// 1. Strip trailing / embedded media t.co short links corresponding to extended_entities.media[].url.
	for _, mu := range mediaShortURLs {
		if strings.TrimSpace(mu) != "" {
			addRep(mu, "")
		}
	}

	// 2. Replace entities.urls[] t.co links with untouched expanded_url; strip self-truncation link pointing at selfID.
	for _, ue := range urls {
		if strings.TrimSpace(ue.ShortURL) == "" {
			continue
		}
		exp := strings.TrimSpace(ue.ExpandedURL)
		if exp == "" {
			continue
		}
		if isSelfStatusURL(exp, selfID) {
			addRep(ue.ShortURL, "")
			continue
		}
		addRep(ue.ShortURL, exp)
	}

	// 3. Unescape HTML entities ONLY on surrounding non-URL text so query parameters like
	// "&copy=", "&reg=", "&para=", or "&amp;" inside expanded_url are never corrupted.
	var sb strings.Builder
	if len(reps) == 0 {
		sb.WriteString(html.UnescapeString(rawText))
	} else {
		sb.Grow(len(rawText) + 32)
		lowerRaw := asciiLower(rawText)
		pos := 0
		for pos < len(rawText) {
			start, end, rep, ok := findNextShortURLMatch(rawText, lowerRaw, pos, reps)
			if !ok {
				sb.WriteString(html.UnescapeString(rawText[pos:]))
				break
			}
			if start > pos {
				sb.WriteString(html.UnescapeString(rawText[pos:start]))
			}
			sb.WriteString(rep)
			pos = end
		}
	}

	// 4. Clean up whitespace left by stripped short URLs while preserving newlines.
	lines := strings.Split(sb.String(), "\n")
	for i, line := range lines {
		for strings.Contains(line, "  ") {
			line = strings.ReplaceAll(line, "  ", " ")
		}
		lines[i] = strings.TrimRight(line, " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func isSelfStatusURL(expandedURL, selfID string) bool {
	if selfID == "" || expandedURL == "" {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(expandedURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if !allowedXMainHosts[host] {
		return false
	}
	m := reStatusIDSuff.FindStringSubmatch(u.Path)
	return len(m) == 2 && strings.TrimLeft(m[1], "0") == selfID
}

func extractEditTweetIDs(ec *rawEditControl) []string {
	if ec == nil {
		return nil
	}
	src := ec.EditTweetIDs
	if len(src) == 0 && ec.EditControlInitial != nil {
		src = ec.EditControlInitial.EditTweetIDs
	}
	if len(src) == 0 {
		return nil
	}
	out := make([]string, 0, len(src))
	for _, raw := range src {
		if s := strings.TrimSpace(raw); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ---------- Safe Degradation for Polls, Articles, Broadcasts/Spaces, and URL Cards ----------

func normalizeCardCoverURL(raw string, allowLocalhost bool) string {
	orig, _ := buildPhotoURLs(raw, allowLocalhost)
	return SafePublicImageURL(orig)
}

func parseDegradedCardAndPoll(
	article *rawArticleWrap,
	card *rawCardWrapper,
	canonicalPostURL string,
	urlEntities []URLEntity,
	allowLocalhost bool,
) (*PollSummary, *RichCard, []MediaItem, bool) {
	// 1. X Articles card (article.article_results.result).
	if article != nil && article.ArticleResults != nil && article.ArticleResults.Result != nil {
		ar := article.ArticleResults.Result
		title := strings.TrimSpace(ar.Title)
		preview := strings.TrimSpace(ar.PreviewText)
		cover := strings.TrimSpace(ar.CoverMediaImgURL)
		if cover == "" && ar.CoverMedia != nil && ar.CoverMedia.MediaInfo != nil {
			cover = strings.TrimSpace(ar.CoverMedia.MediaInfo.OriginalImgURL)
		}
		artURL := canonicalPostURL
		if id := strings.TrimSpace(ar.RestID); id != "" && reArticleID.MatchString(id) {
			artURL = "https://x.com/i/article/" + id
		}
		if title != "" || preview != "" {
			return nil, &RichCard{
				Kind:        CardKindArticle,
				Label:       "X 文章",
				Title:       title,
				Desc:        preview,
				URL:         SafePublicWebURL(artURL),
				CoverURL:    normalizeCardCoverURL(cover, allowLocalhost),
				Unsupported: true,
			}, nil, false
		}
	}

	if card == nil || card.Legacy == nil {
		return nil, nil, nil, false
	}

	name := strings.TrimSpace(card.Legacy.Name)
	lowerName := strings.ToLower(name)
	strVals := make(map[string]string, len(card.Legacy.BindingValues))
	boolVals := make(map[string]bool)
	imgVals := make(map[string]string)
	for _, bv := range card.Legacy.BindingValues {
		k := strings.TrimSpace(bv.Key)
		if k == "" {
			continue
		}
		if s := strings.TrimSpace(bv.Value.StringValue); s != "" {
			strVals[k] = s
		}
		if strings.EqualFold(bv.Value.Type, "BOOLEAN") {
			boolVals[k] = bv.Value.BoolValue
		}
		if bv.Value.ImageValue != nil && strings.TrimSpace(bv.Value.ImageValue.URL) != "" {
			imgVals[k] = strings.TrimSpace(bv.Value.ImageValue.URL)
		}
	}

	resolveCardURL := func(raw string) string {
		s := strings.TrimSpace(raw)
		for _, ue := range urlEntities {
			if sameShortURL(ue.ShortURL, s) && ue.ExpandedURL != "" {
				s = ue.ExpandedURL
				break
			}
		}
		if s == "" {
			return SafePublicWebURL(canonicalPostURL)
		}
		return SafePublicWebURL(s)
	}

	// 2. Poll card (poll[2-4]choice_*).
	if rePollCardName.MatchString(lowerName) {
		var options []PollOption
		var total int64
		var descParts []string
		for pos := 1; pos <= 4; pos++ {
			lbl := strVals[fmt.Sprintf("choice%d_label", pos)]
			if lbl == "" {
				continue
			}
			cnt, _ := strconv.ParseInt(strVals[fmt.Sprintf("choice%d_count", pos)], 10, 64)
			options = append(options, PollOption{
				Position: pos,
				Label:    lbl,
				Votes:    cnt,
			})
			total += cnt
			descParts = append(descParts, fmt.Sprintf("%d. %s", pos, lbl))
		}
		if len(options) > 0 {
			poll := &PollSummary{
				Options:    options,
				EndTime:    strVals["end_datetime_utc"],
				Final:      boolVals["counts_are_final"],
				TotalVotes: total,
			}
			return poll, &RichCard{
				Kind:        CardKindVote,
				Label:       "投票",
				Title:       fmt.Sprintf("投票（%d 个选项）", len(options)),
				Desc:        strings.Join(descParts, " / "),
				URL:         SafePublicWebURL(canonicalPostURL),
				Unsupported: true,
			}, nil, false
		}
	}

	// 3. Broadcast / Spaces card (NEVER creates video cache entry; must display exact LiveUnsupportedText).
	if containsAny(lowerName, "broadcast", "audiospace", "periscope", "live_event") {
		title := firstNonEmpty(strVals["broadcast_title"], strVals["title"], strVals["event_title"], "X 直播 / Spaces")
		cardURL := firstNonEmpty(strVals["broadcast_url"], strVals["card_url"], card.Legacy.URL)
		if spaceID := strVals["id"]; spaceID != "" && containsAny(lowerName, "audiospace") {
			cardURL = "https://x.com/i/spaces/" + spaceID
		} else if bID := strVals["broadcast_id"]; bID != "" && containsAny(lowerName, "broadcast") {
			cardURL = "https://x.com/i/broadcasts/" + bID
		}
		cover := firstNonEmpty(
			imgVals["broadcast_thumbnail_original"],
			imgVals["photo_image_full_size_original"],
			imgVals["thumbnail_image_original"],
			imgVals["broadcast_thumbnail_large"],
			imgVals["broadcast_thumbnail"],
			imgVals["thumbnail_image_large"],
		)
		return nil, &RichCard{
			Kind:        CardKindLive,
			Label:       "直播 / Spaces",
			Title:       title,
			Desc:        LiveUnsupportedText,
			URL:         resolveCardURL(cardURL),
			CoverURL:    normalizeCardCoverURL(cover, allowLocalhost),
			Unsupported: true,
		}, nil, false
	}

	// 4. Unified card (may wrap broadcast/spaces, article, web link, or media_entities).
	if strings.Contains(lowerName, "unified_card") {
		if ucRaw := strVals["unified_card"]; ucRaw != "" {
			rc, ucMedia, ucHLS := parseUnifiedCardJSON(ucRaw, canonicalPostURL, resolveCardURL, allowLocalhost)
			if rc != nil || len(ucMedia) > 0 {
				return nil, rc, ucMedia, ucHLS
			}
		}
	}

	// 5. Article card fallback via card.legacy.name.
	if strings.Contains(lowerName, "article") {
		title := firstNonEmpty(strVals["title"], "X 文章")
		desc := firstNonEmpty(strVals["description"], strVals["preview_text"])
		cover := firstNonEmpty(
			imgVals["summary_photo_image_original"],
			imgVals["photo_image_full_size_original"],
			imgVals["thumbnail_image_original"],
			imgVals["summary_photo_image_large"],
			imgVals["thumbnail_image_large"],
		)
		return nil, &RichCard{
			Kind:        CardKindArticle,
			Label:       "X 文章",
			Title:       title,
			Desc:        desc,
			URL:         resolveCardURL(firstNonEmpty(strVals["card_url"], card.Legacy.URL)),
			CoverURL:    normalizeCardCoverURL(cover, allowLocalhost),
			Unsupported: true,
		}, nil, false
	}

	// 6. Standard URL / summary / summary_large_image / player card.
	title := firstNonEmpty(strVals["title"], strVals["vanity_url"], strVals["domain"])
	desc := strVals["description"]
	cover := firstNonEmpty(
		imgVals["summary_photo_image_original"],
		imgVals["photo_image_full_size_original"],
		imgVals["thumbnail_image_original"],
		imgVals["player_image_original"],
		imgVals["summary_photo_image_large"],
		imgVals["thumbnail_image_large"],
		imgVals["player_image_large"],
	)
	cardURL := resolveCardURL(firstNonEmpty(strVals["card_url"], card.Legacy.URL))
	if title == "" && desc == "" && cardURL == "" {
		return nil, nil, nil, false
	}
	return nil, &RichCard{
		Kind:        CardKindWebpage,
		Label:       "网页链接",
		Title:       title,
		Desc:        desc,
		URL:         cardURL,
		CoverURL:    normalizeCardCoverURL(cover, allowLocalhost),
		Unsupported: true,
	}, nil, false
}

func parseUnifiedCardJSON(raw string, canonicalPostURL string, resolveCardURL func(string) string, allowLocalhost bool) (*RichCard, []MediaItem, bool) {
	var uc struct {
		Type   string `json:"type"`
		Layout *struct {
			Type string `json:"type"`
			Data struct {
				Components []string   `json:"components"`
				Slides     [][]string `json:"slides"`
			} `json:"data"`
		} `json:"layout"`
		DestinationObjects map[string]struct {
			Type string `json:"type"`
			Data struct {
				URLData *struct {
					URL       string `json:"url"`
					VanityURL string `json:"vanity"`
				} `json:"url_data"`
			} `json:"data"`
		} `json:"destination_objects"`
		ComponentObjects map[string]struct {
			Type string `json:"type"`
			Data struct {
				ID        string `json:"id"`
				MediaList []struct {
					ID string `json:"id"`
				} `json:"media_list"`
				Title *struct {
					Content string `json:"content"`
				} `json:"title"`
				Subtitle *struct {
					Content string `json:"content"`
				} `json:"subtitle"`
			} `json:"data"`
		} `json:"component_objects"`
		MediaEntities map[string]rawMediaEntity `json:"media_entities"`
	}
	if err := decodeJSONUseNumber([]byte(raw), &uc); err != nil {
		return nil, nil, false
	}

	compOrder := make([]string, 0, len(uc.ComponentObjects))
	seenComp := make(map[string]bool, len(uc.ComponentObjects))
	addComp := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" || seenComp[k] {
			return
		}
		if _, ok := uc.ComponentObjects[k]; ok {
			seenComp[k] = true
			compOrder = append(compOrder, k)
		}
	}
	if uc.Layout != nil {
		for _, k := range uc.Layout.Data.Components {
			addComp(k)
		}
		for _, slide := range uc.Layout.Data.Slides {
			for _, k := range slide {
				addComp(k)
			}
		}
	}
	restComps := make([]string, 0, len(uc.ComponentObjects))
	for k := range uc.ComponentObjects {
		if !seenComp[k] {
			restComps = append(restComps, k)
		}
	}
	sort.Strings(restComps)
	compOrder = append(compOrder, restComps...)

	var title, desc, link string
	var mediaKeysOrder []string
	seenMediaRef := make(map[string]bool, len(uc.MediaEntities))
	addMediaRef := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" || seenMediaRef[k] {
			return
		}
		if _, ok := uc.MediaEntities[k]; ok {
			seenMediaRef[k] = true
			mediaKeysOrder = append(mediaKeysOrder, k)
		}
	}
	for _, ck := range compOrder {
		comp := uc.ComponentObjects[ck]
		if title == "" && comp.Data.Title != nil {
			title = strings.TrimSpace(comp.Data.Title.Content)
		}
		if desc == "" && comp.Data.Subtitle != nil {
			desc = strings.TrimSpace(comp.Data.Subtitle.Content)
		}
		if comp.Data.ID != "" {
			addMediaRef(comp.Data.ID)
		}
		for _, ml := range comp.Data.MediaList {
			addMediaRef(ml.ID)
		}
	}
	restMedia := make([]string, 0, len(uc.MediaEntities))
	for mk := range uc.MediaEntities {
		if !seenMediaRef[mk] {
			restMedia = append(restMedia, mk)
		}
	}
	sort.Strings(restMedia)
	mediaKeysOrder = append(mediaKeysOrder, restMedia...)

	destKeys := make([]string, 0, len(uc.DestinationObjects))
	for dk := range uc.DestinationObjects {
		destKeys = append(destKeys, dk)
	}
	sort.Strings(destKeys)
	for _, dk := range destKeys {
		dest := uc.DestinationObjects[dk]
		if link == "" && dest.Data.URLData != nil {
			link = strings.TrimSpace(dest.Data.URLData.URL)
		}
	}

	if resolveCardURL != nil {
		link = resolveCardURL(link)
	} else {
		if link == "" {
			link = canonicalPostURL
		}
		link = SafePublicWebURL(link)
	}

	var orderedRawMedia []rawMediaEntity
	for _, mk := range mediaKeysOrder {
		rm := uc.MediaEntities[mk]
		if strings.TrimSpace(rm.MediaKey) == "" {
			rm.MediaKey = mk
		}
		orderedRawMedia = append(orderedRawMedia, rm)
	}
	parsedMedia, _, hasHLS := parseMediaEntities(orderedRawMedia, allowLocalhost)
	var coverURL string
	for _, m := range parsedMedia {
		if coverURL == "" && m.PublicPreviewURL != "" {
			coverURL = m.PublicPreviewURL
			break
		}
	}

	lowerType := strings.ToLower(uc.Type)
	if containsAny(lowerType, "broadcast", "audiospace", "live") {
		// Broadcast/Spaces unified cards never create video cache entries.
		return &RichCard{
			Kind:        CardKindLive,
			Label:       "直播 / Spaces",
			Title:       firstNonEmpty(title, "X 直播 / Spaces"),
			Desc:        LiveUnsupportedText,
			URL:         link,
			CoverURL:    coverURL,
			Unsupported: true,
		}, nil, false
	}
	var rc *RichCard
	if title != "" || desc != "" {
		rc = &RichCard{
			Kind:        CardKindWebpage,
			Label:       "网页链接",
			Title:       title,
			Desc:        desc,
			URL:         link,
			CoverURL:    coverURL,
			Unsupported: true,
		}
	}
	return rc, parsedMedia, hasHLS
}

// ---------- Timestamp & Public URL Sanitization Helpers ----------

const xTimeLayout = "Mon Jan 02 15:04:05 -0700 2006"

func parseXCreatedAt(raw, statusID string) int64 {
	s := strings.TrimSpace(raw)
	if s != "" {
		if t, err := time.Parse(xTimeLayout, s); err == nil {
			return t.UTC().Unix()
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.UTC().Unix()
		}
	}
	if sf, err := ParseSnowflakeID(statusID); err == nil && sf.IsSnowflake {
		return sf.Timestamp.Unix()
	}
	return 0
}

// HasSignedQueryMarker reports whether raw contains ephemeral signature / auth query markers
// that must never be persisted to snapshots, manifests, or logs (NFR-SEC-005).
func HasSignedQueryMarker(raw string) bool {
	lower := strings.ToLower(raw)
	return containsAny(lower,
		"x-amz-signature",
		"x-amz-credential",
		"x-amz-security-token",
		"signature=",
		"signature%3d",
		"sig=",
		"sig%3d",
		"expires=",
		"expires%3d",
		"policy=",
		"key-pair-id=",
		"token=",
		"token%3d",
		"auth_token=",
		"ct0=",
	)
}

// SafePublicImageURL returns raw only when it is an unsigned public pbs.twimg.com image URL
// safe to store in updates.db snapshots (never returns video.twimg.com or signed URLs).
func SafePublicImageURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || HasSignedQueryMarker(s) {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "pbs.twimg.com" {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return ""
	}
	return u.String()
}

// SafePublicWebURL returns raw only when it is a safe public HTTP(S) web page URL without
// credentials or signed CDN query tokens.
func SafePublicWebURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || HasSignedQueryMarker(s) {
		return ""
	}
	for _, r := range s {
		if r <= 0x1f || r == 0x7f || unicode.IsSpace(r) || r == '\\' {
			return ""
		}
	}
	u, err := url.Parse(s)
	if err != nil || !u.IsAbs() || u.Host == "" || strings.TrimSpace(u.Hostname()) == "" || u.User != nil {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if isForbiddenWebMediaHost(host) {
		return ""
	}
	u.Scheme = strings.ToLower(u.Scheme)
	return u.String()
}

func isForbiddenWebMediaHost(host string) bool {
	return host == "video.twimg.com" || strings.HasSuffix(host, ".video.twimg.com") ||
		host == "video-s.twimg.com" ||
		host == "pbs.twimg.com" ||
		host == "ton.x.com" ||
		host == "ton.twitter.com" ||
		host == "pscp.tv" || strings.HasSuffix(host, ".pscp.tv") ||
		host == "periscope.tv" || strings.HasSuffix(host, ".periscope.tv") ||
		host == "weibocdn.com" || strings.HasSuffix(host, ".weibocdn.com") ||
		host == "video.weibo.com" ||
		host == "sinaimg.cn" || strings.HasSuffix(host, ".sinaimg.cn")
}

func isPromotedOrNoiseEntryID(entryID string) bool {
	lower := strings.ToLower(strings.TrimSpace(entryID))
	if lower == "" {
		return false
	}
	for _, pref := range []string{
		"promoted-",
		"promotedtweet-",
		"who-to-",
		"who-to-follow-",
		"who-to-subscribe-",
		"topics-module-",
		"label-",
		"messageprompt-",
		"tombstone-",
		"cursor-",
	} {
		if strings.HasPrefix(lower, pref) {
			return true
		}
	}
	return false
}

func hasNonEmptyRawJSON(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) || bytes.Equal(t, []byte("{}")) || bytes.Equal(t, []byte("[]")) || bytes.Equal(t, []byte("false")) {
		return false
	}
	return true
}
