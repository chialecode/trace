package weibo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"trace.invalid/trace/internal/site"
)

// Rule types mapped per docs/research/weibo.md §13.1 #4.
const (
	RuleTypeForward = "forward"
	RuleTypeVideo   = "video"
	RuleTypeDraw    = "draw"
	RuleTypeWord    = "word"
)

// Media item kinds within a Weibo post's ordered media list.
const (
	MediaKindImage     = "image"
	MediaKindGIF       = "gif"
	MediaKindLivePhoto = "live_photo"
	MediaKindVideo     = "video"
)

// Rich card kinds for degraded non-media page_info attachments (weibo.md §4.6).
const (
	CardKindArticle = "article"
	CardKindVote    = "vote"
	CardKindMusic   = "music"
	CardKindWebpage = "webpage"
	CardKindLive    = "live"
)

// StreamSelectOptions controls video stream preference when parsing playback_list.
type StreamSelectOptions struct {
	PreferredCodec string   // "avc" (default), "hevc", or "av1"
	CodecOrder     []string // optional ranked codec preference list (e.g. ["avc", "av1", "hevc"])
	MaxResolution  int      // optional upper cap on short-edge pixels (0 = unlimited)
}

// PostOptions configures GetPost and GetVideo behavior.
type PostOptions struct {
	StreamOptions           StreamSelectOptions
	AuthorUID               string // optional author UID for contextual weibo.com/<uid>/<mblogid> Referer
	ExpectedEditCount       int    // optional post.EditCount hint to avoid trailing editHistory page fetches
	SkipLongTextFetch       bool
	SkipOriginFetch         bool
	SkipHostPostLookup      bool
	SkipTVComponentFallback bool
	ImageURLRewriter        func(picID, rawURL string) (preferredURL string, ok bool)
	UnauthenticatedCall     bool // used only by ACT-022 V-09 guest-vs-login video quality comparison
}

// AuthorSummary holds normalized creator metadata embedded in posts and profiles.
type AuthorSummary struct {
	UID            string `json:"uid"`
	ScreenName     string `json:"screenName"`
	AvatarURL      string `json:"avatarUrl,omitempty"`
	Domain         string `json:"domain,omitempty"`
	Description    string `json:"description,omitempty"`
	Verified       bool   `json:"verified,omitempty"`
	VerifiedType   int    `json:"verifiedType,omitempty"`
	VerifiedReason string `json:"verifiedReason,omitempty"`
	StatusesCount  int    `json:"statusesCount,omitempty"`
	FollowersCount int64  `json:"followersCount,omitempty"`
	FriendsCount   int64  `json:"friendsCount,omitempty"`
	IsMuteUser     bool   `json:"isMuteUser,omitempty"`
}

// PostStats holds online-only engagement counters (never cached to disk per DEC-040).
type PostStats struct {
	RepostsCount   int64 `json:"repostsCount"`
	CommentsCount  int64 `json:"commentsCount"`
	AttitudesCount int64 `json:"attitudesCount"`
}

// VisibilityInfo holds Weibo visible.type / list_id metadata (weibo.md §4.7).
type VisibilityInfo struct {
	Type   int    `json:"type"`
	ListID string `json:"listId,omitempty"`
	Label  string `json:"label"`
}

// URLStructItem captures one short-URL mapping from url_struct (used to expand t.cn in text locally).
type URLStructItem struct {
	ShortURL     string `json:"shortUrl,omitempty"`
	LongURL      string `json:"longUrl,omitempty"`
	OriURL       string `json:"oriUrl,omitempty"`
	URLTitle     string `json:"urlTitle,omitempty"`
	InlinePicURL string `json:"-"`
}

// ImageAsset represents one ordered media entry (image, GIF, LivePhoto, or mixed-post video).
// Ephemeral/signed download URLs are tagged json:"-" so they never persist into snapshots or logs.
type ImageAsset struct {
	Index              int          `json:"index"` // 1-based
	PicID              string       `json:"picId,omitempty"`
	ObjectID           string       `json:"objectId,omitempty"`
	Kind               string       `json:"kind"` // MediaKindImage, MediaKindGIF, MediaKindLivePhoto, MediaKindVideo
	FromOrigin         bool         `json:"fromOrigin,omitempty"`
	Width              int          `json:"width,omitempty"`
	Height             int          `json:"height,omitempty"`
	DurationSec        int          `json:"durationSec,omitempty"`
	PublicPreviewURL   string       `json:"publicPreviewUrl,omitempty"` // only unsigned sinaimg.cn URL
	URL                string       `json:"-"`
	FallbackURLs       []string     `json:"-"`
	WatermarkFreeURL   string       `json:"-"` // optional companion /oslarge/ URL (never replaces official original URL)
	MotionURL          string       `json:"-"` // LivePhoto .mov/.mp4 or mixed video .mp4
	MotionFallbackURLs []string     `json:"-"`
	GIFVideoURL        string       `json:"-"` // optional transcoded MP4 for GIF (primary is original .gif in URL)
	NeedsLivePhotoHop  bool         `json:"needsLivePhotoHop,omitempty"`
	HLSOnly            bool         `json:"hlsOnly,omitempty"`
	HLSURLs            []string     `json:"-"`
	LegacyFallback     bool         `json:"legacyFallback,omitempty"`
	TVComponentChecked bool         `json:"tvComponentChecked,omitempty"`
	VideoStream        *VideoStream `json:"videoStream,omitempty"`
}

// VideoStream represents one normalized progressive MP4 stream candidate.
type VideoStream struct {
	Label           string   `json:"label,omitempty"`
	QualityIndex    int      `json:"qualityIndex,omitempty"`
	QualityLabel    string   `json:"qualityLabel,omitempty"`
	QualityDesc     string   `json:"qualityDesc,omitempty"`
	ShortEdge       int      `json:"shortEdge,omitempty"`
	Width           int      `json:"width,omitempty"`
	Height          int      `json:"height,omitempty"`
	FPS             int      `json:"fps,omitempty"`
	Bitrate         int64    `json:"bitrate,omitempty"`
	Size            int64    `json:"size,omitempty"`
	DurationSec     int      `json:"durationSec,omitempty"`
	Codec           string   `json:"codec"` // "avc", "hevc", or "av1"
	VideoCodec      string   `json:"videoCodec,omitempty"`
	AudioCodec      string   `json:"audioCodec,omitempty"`
	AudioSampleRate int      `json:"audioSampleRate,omitempty"`
	AudioChannels   int      `json:"audioChannels,omitempty"`
	DynamicRange    string   `json:"dynamicRange,omitempty"`
	AudioOnly       bool     `json:"audioOnly,omitempty"`
	URL             string   `json:"-"`
	FallbackURLs    []string `json:"-"`
}

// VideoAsset represents a downloadable progressive MP4 video attached to a post or 1034: page.
type VideoAsset struct {
	ObjectID           string        `json:"objectId,omitempty"`
	Title              string        `json:"title,omitempty"`
	DurationSec        int           `json:"durationSec,omitempty"`
	PublicCoverURL     string        `json:"publicCoverUrl,omitempty"`
	CoverURL           string        `json:"-"`
	Selected           *VideoStream  `json:"selected,omitempty"`
	Streams            []VideoStream `json:"streams,omitempty"`
	AudioOnly          bool          `json:"audioOnly,omitempty"`
	HLSOnly            bool          `json:"hlsOnly,omitempty"`
	HLSURLs            []string      `json:"-"`
	LegacyFallback     bool          `json:"legacyFallback,omitempty"`
	TVComponentChecked bool          `json:"tvComponentChecked,omitempty"`
}

// RichCard represents a degraded non-video/non-image card attachment (article, vote, music, webpage, live).
type RichCard struct {
	Kind            string `json:"kind"` // CardKindArticle, CardKindVote, CardKindMusic, CardKindWebpage, CardKindLive
	Label           string `json:"label"`
	Title           string `json:"title,omitempty"`
	Desc            string `json:"desc,omitempty"`
	URL             string `json:"url,omitempty"`
	CoverURL        string `json:"coverUrl,omitempty"`
	RuntimeCoverURL string `json:"-"` // transient in-memory download/display URL (never serialized)
	ObjectID        string `json:"objectId,omitempty"`
	Unsupported     bool   `json:"unsupported"`
}

// EffectiveCoverURL returns the best transient cover URL for downloading or
// online preview without exposing signed query parameters in serialized fields.
func (c *RichCard) EffectiveCoverURL() string {
	if c == nil {
		return ""
	}
	if u := strings.TrimSpace(c.RuntimeCoverURL); u != "" {
		return u
	}
	return strings.TrimSpace(c.CoverURL)
}

// Post represents a normalized Weibo post (weibo.md §4).
type Post struct {
	Mid               string                `json:"mid"`
	MblogID           string                `json:"mblogid"`
	Author            AuthorSummary         `json:"author"`
	CreatedAt         int64                 `json:"createdAt"`
	CreatedAtRaw      string                `json:"createdAtRaw,omitempty"`
	Text              string                `json:"text"`
	TextRaw           string                `json:"textRaw,omitempty"`
	IsLongText        bool                  `json:"isLongText,omitempty"`
	LongTextFetched   bool                  `json:"longTextFetched,omitempty"`
	Source            string                `json:"source,omitempty"`
	RegionName        string                `json:"regionName,omitempty"`
	EditCount         int                   `json:"editCount,omitempty"`
	IsTop             bool                  `json:"isTop,omitempty"`
	IsRetweet         bool                  `json:"isRetweet,omitempty"`
	IsFastRetweet     bool                  `json:"isFastRetweet,omitempty"`
	OriMid            string                `json:"oriMid,omitempty"`
	Retweeted         *Post                 `json:"retweeted,omitempty"`
	MediaIncomplete   bool                  `json:"mediaIncomplete,omitempty"`
	OriginIncomplete  bool                  `json:"originIncomplete,omitempty"`
	RuleType          string                `json:"ruleType"` // RuleTypeForward, RuleTypeVideo, RuleTypeDraw, RuleTypeWord
	Visible           VisibilityInfo        `json:"visible"`
	Images            []ImageAsset          `json:"images,omitempty"`
	Video             *VideoAsset           `json:"video,omitempty"`
	Card              *RichCard             `json:"card,omitempty"`
	Stats             PostStats             `json:"stats"`
	Links             []site.TextLink       `json:"links,omitempty"`
	URLMappings       []URLStructItem       `json:"urlMappings,omitempty"`
	CanonicalURL      string                `json:"canonicalUrl"`
	Unavailable       bool                  `json:"unavailable,omitempty"`
	UnavailableKind   string                `json:"unavailableKind,omitempty"`
	UnavailableReason string                `json:"unavailableReason,omitempty"`
	rawHTML           string                `json:"-"`
	topicCandidates   []weiboTopicCandidate `json:"-"`
}

// VideoPageResult holds the result of resolving a standalone 1034:<oid> video page via /tv/api/component.
// When HostPost is non-nil, the 1034: video normalized cleanly onto its host Weibo post.
type VideoPageResult struct {
	ObjectID     string      `json:"objectId"`
	HostMid      string      `json:"hostMid,omitempty"`
	HostPost     *Post       `json:"hostPost,omitempty"`
	Title        string      `json:"title,omitempty"`
	AuthorUID    string      `json:"authorUid,omitempty"`
	AuthorName   string      `json:"authorName,omitempty"`
	Video        *VideoAsset `json:"video,omitempty"`
	CanonicalURL string      `json:"canonicalUrl"`
}

// --- Raw JSON decoding structs (always UseNumber / RawMessage for IDs) ---

type rawWeiboUser struct {
	ID              json.RawMessage `json:"id"`
	IDStr           string          `json:"idstr"`
	ScreenName      string          `json:"screen_name"`
	AvatarHD        string          `json:"avatar_hd"`
	AvatarLarge     string          `json:"avatar_large"`
	ProfileImageURL string          `json:"profile_image_url"`
	Description     string          `json:"description"`
	Domain          string          `json:"domain"`
	Verified        bool            `json:"verified"`
	VerifiedType    json.RawMessage `json:"verified_type"`
	VerifiedReason  string          `json:"verified_reason"`
	StatusesCount   json.RawMessage `json:"statuses_count"`
	FollowersCount  json.RawMessage `json:"followers_count"`
	FriendsCount    json.RawMessage `json:"friends_count"`
	CoverImagePhone string          `json:"cover_image_phone"`
	Remark          string          `json:"remark"`
	SpecialFollow   json.RawMessage `json:"special_follow"`
	IsMuteUser      json.RawMessage `json:"is_muteuser"`
}

func (u *rawWeiboUser) uidString() string {
	if u == nil {
		return ""
	}
	if s := strings.TrimSpace(u.IDStr); s != "" {
		if norm, err := site.NormalizeUID(site.Weibo, s); err == nil {
			return norm
		}
		return s
	}
	if s := rawNumberOrString(u.ID); s != "" {
		if norm, err := site.NormalizeUID(site.Weibo, s); err == nil {
			return norm
		}
		return s
	}
	return ""
}

func (u *rawWeiboUser) toAuthorSummary(allowLocalhost bool) AuthorSummary {
	if u == nil {
		return AuthorSummary{}
	}
	return AuthorSummary{
		UID:            u.uidString(),
		ScreenName:     strings.TrimSpace(u.ScreenName),
		AvatarURL:      pickBestAvatarURL(u, allowLocalhost),
		Domain:         strings.TrimSpace(u.Domain),
		Description:    strings.TrimSpace(u.Description),
		Verified:       u.Verified,
		VerifiedType:   parseJSONInt(u.VerifiedType),
		VerifiedReason: strings.TrimSpace(u.VerifiedReason),
		StatusesCount:  parseJSONInt(u.StatusesCount),
		FollowersCount: parseJSONInt64(u.FollowersCount),
		FriendsCount:   parseJSONInt64(u.FriendsCount),
		IsMuteUser:     parseJSONBoolOrInt(u.IsMuteUser),
	}
}

func pickBestAvatarURL(u *rawWeiboUser, allowLocalhost bool) string {
	if u == nil {
		return ""
	}
	for _, cand := range []string{u.AvatarHD, u.AvatarLarge, u.ProfileImageURL} {
		if n := normalizeWeiboMediaURL(cand, allowLocalhost); n != "" {
			return n
		}
	}
	return ""
}

type rawPicVariant struct {
	URL    string          `json:"url"`
	Width  json.RawMessage `json:"width"`
	Height json.RawMessage `json:"height"`
	Type   string          `json:"type"`
}

type rawPicInfo struct {
	PicID      string         `json:"pic_id"`
	Type       string         `json:"type"` // "pic", "gif", "livephoto"
	Video      string         `json:"video"`
	Thumbnail  *rawPicVariant `json:"thumbnail"`
	BMiddle    *rawPicVariant `json:"bmiddle"`
	Large      *rawPicVariant `json:"large"`
	MW2000     *rawPicVariant `json:"mw2000"`
	Original   *rawPicVariant `json:"original"`
	Largest    *rawPicVariant `json:"largest"`
	LargeCover *rawPicVariant `json:"largecover"`
	WOriginal  *rawPicVariant `json:"woriginal"`
}

type rawPlaybackMeta struct {
	Label        string          `json:"label"`
	QualityIndex json.RawMessage `json:"quality_index"`
	QualityLabel string          `json:"quality_label"`
	QualityDesc  string          `json:"quality_desc"`
	QualityClass string          `json:"quality_class"`
	IsHidden     json.RawMessage `json:"is_hidden"`
}

type rawPlaybackPlayInfo struct {
	URL             string          `json:"url"`
	Mime            string          `json:"mime"`
	Protocol        string          `json:"protocol"`
	Width           json.RawMessage `json:"width"`
	Height          json.RawMessage `json:"height"`
	FPS             json.RawMessage `json:"fps"`
	Bitrate         json.RawMessage `json:"bitrate"`
	Size            json.RawMessage `json:"size"`
	Duration        json.RawMessage `json:"duration"`
	VideoCodec      string          `json:"video_codecs"`
	AudioCodec      string          `json:"audio_codecs"`
	AudioSampleRate json.RawMessage `json:"audio_sample_rate"`
	AudioChannels   json.RawMessage `json:"audio_channels"`
	Extension       *struct {
		TranscodeInfo *struct {
			OriginVideoDR string `json:"origin_video_dr"`
		} `json:"transcode_info"`
	} `json:"extension"`
}

type rawPlaybackEntry struct {
	Meta     *rawPlaybackMeta     `json:"meta"`
	PlayInfo *rawPlaybackPlayInfo `json:"play_info"`
}

type rawMediaInfo struct {
	Name         string             `json:"name"`
	H5URL        string             `json:"h5_url"`
	StreamURL    string             `json:"stream_url"`
	StreamURLHD  string             `json:"stream_url_hd"`
	MP44KMP4     string             `json:"mp4_4k_mp4"`
	MP42KMP4     string             `json:"mp4_2k_mp4"`
	MP41080P     string             `json:"mp4_1080p_mp4"`
	MP4HDURL     string             `json:"mp4_hd_url"`
	MP4HDMP4     string             `json:"mp4_hd_mp4"`
	MP4SDURL     string             `json:"mp4_sd_url"`
	MP4LDMP4     string             `json:"mp4_ld_mp4"`
	MP4720P      string             `json:"mp4_720p_mp4"`
	HEVCMP44K    string             `json:"hevc_mp4_4k"`
	HEVCMP42K    string             `json:"hevc_mp4_2k"`
	HEVCMP41080P string             `json:"hevc_mp4_1080p"`
	H265MP41080P string             `json:"h265_mp4_1080p"`
	H265MP4HD    string             `json:"h265_mp4_hd"`
	H265MP4LD    string             `json:"h265_mp4_ld"`
	HEVCMP4HD    string             `json:"hevc_mp4_hd"`
	HEVCMP4720P  string             `json:"hevc_mp4_720p"`
	ReplayHD     string             `json:"replay_hd"`
	ReplayLD     string             `json:"replay_ld"`
	URLs         map[string]string  `json:"urls"`
	LiveStatus   json.RawMessage    `json:"live_status"`
	Duration     json.RawMessage    `json:"duration"`
	PlaybackList []rawPlaybackEntry `json:"playback_list"`
	OnlineUsers  string             `json:"online_users"`
	VideoTitle   string             `json:"video_title"`
	BigPicInfo   *rawPicInfo        `json:"big_pic_info"`
	PicBig       *rawPicVariant     `json:"pic_big"`
	VideoDetails json.RawMessage    `json:"video_details"`
}

type rawPageInfo struct {
	Type       json.RawMessage   `json:"type"`
	ObjectType string            `json:"object_type"`
	ObjectID   string            `json:"object_id"`
	PageURL    string            `json:"page_url"`
	PageTitle  string            `json:"page_title"`
	PageDesc   string            `json:"page_desc"`
	Content1   string            `json:"content1"`
	Content2   string            `json:"content2"`
	PagePic    json.RawMessage   `json:"page_pic"`
	URLs       map[string]string `json:"urls"`
	PicInfo    *struct {
		PicBig    *rawPicVariant `json:"pic_big"`
		PicMiddle *rawPicVariant `json:"pic_middle"`
		PicSmall  *rawPicVariant `json:"pic_small"`
	} `json:"pic_info"`
	MediaInfo *rawMediaInfo `json:"media_info"`
}

type rawMixMediaItem struct {
	ID   string          `json:"id"`
	Type string          `json:"type"` // "pic" or "video"
	Data json.RawMessage `json:"data"`
}

type rawMixMediaInfo struct {
	Items []rawMixMediaItem `json:"items"`
}

type rawURLStruct struct {
	ShortURL   string                 `json:"short_url"`
	LongURL    string                 `json:"long_url"`
	OriURL     string                 `json:"ori_url"`
	URLTitle   string                 `json:"url_title"`
	ObjectType string                 `json:"object_type"`
	URLTypePic string                 `json:"url_type_pic"`
	PicInfos   map[string]*rawPicInfo `json:"pic_infos"`
}

type rawLongText struct {
	LongTextContent string          `json:"longTextContent"`
	URLStruct       []rawURLStruct  `json:"url_struct"`
	TopicStruct     json.RawMessage `json:"topic_struct"`
	TagStruct       json.RawMessage `json:"tag_struct"`
}

type rawPost struct {
	ID            json.RawMessage `json:"id"`
	IDStr         string          `json:"idstr"`
	Mid           json.RawMessage `json:"mid"`
	MblogID       string          `json:"mblogid"`
	Bid           string          `json:"bid"`
	CreatedAt     string          `json:"created_at"`
	Text          string          `json:"text"`
	TextRaw       string          `json:"text_raw"`
	IsLongText    json.RawMessage `json:"isLongText"`
	LongText      *rawLongText    `json:"longText"`
	ContinueTag   json.RawMessage `json:"continue_tag"`
	Source        string          `json:"source"`
	RegionName    string          `json:"region_name"`
	EditCount     json.RawMessage `json:"edit_count"`
	IsTop         json.RawMessage `json:"isTop"`
	MblogType     json.RawMessage `json:"mblogtype"`
	IsPaid        json.RawMessage `json:"is_paid"`
	Promotion     json.RawMessage `json:"promotion"`
	ProfileTypeID string          `json:"profile_type_id"`
	OriMid        json.RawMessage `json:"ori_mid"`
	Deleted       json.RawMessage `json:"deleted"`
	Title         *struct {
		Text string `json:"text"`
	} `json:"title"`
	User            *rawWeiboUser          `json:"user"`
	RetweetedStatus *rawPost               `json:"retweeted_status"`
	PicNum          json.RawMessage        `json:"pic_num"`
	PicIDs          []string               `json:"pic_ids"`
	PicInfos        map[string]*rawPicInfo `json:"pic_infos"`
	Pics            json.RawMessage        `json:"pics"`
	PicURLs         json.RawMessage        `json:"pic_urls"`
	LivePhoto       []string               `json:"live_photo"`
	ThumbnailPic    string                 `json:"thumbnail_pic"`
	BMiddlePic      string                 `json:"bmiddle_pic"`
	OriginalPic     string                 `json:"original_pic"`
	MixMediaIDs     []string               `json:"mix_media_ids"`
	MixMediaInfo    *rawMixMediaInfo       `json:"mix_media_info"`
	PageInfo        *rawPageInfo           `json:"page_info"`
	URLStruct       []rawURLStruct         `json:"url_struct"`
	TopicStruct     json.RawMessage        `json:"topic_struct"`
	TagStruct       json.RawMessage        `json:"tag_struct"`
	Visible         *struct {
		Type   json.RawMessage `json:"type"`
		ListID json.RawMessage `json:"list_id"`
	} `json:"visible"`
	RepostsCount   json.RawMessage `json:"reposts_count"`
	CommentsCount  json.RawMessage `json:"comments_count"`
	AttitudesCount json.RawMessage `json:"attitudes_count"`
}

func (r *rawPost) midString() string {
	if r == nil {
		return ""
	}
	if s := strings.TrimSpace(r.IDStr); s != "" {
		return s
	}
	if s := rawNumberOrString(r.Mid); s != "" {
		return s
	}
	return rawNumberOrString(r.ID)
}

func (r *rawPost) mblogIDString() string {
	if r == nil {
		return ""
	}
	if s := strings.TrimSpace(r.MblogID); s != "" {
		return s
	}
	if s := strings.TrimSpace(r.Bid); s != "" {
		return s
	}
	if mid := r.midString(); mid != "" {
		if mb, err := MidToMblogID(mid); err == nil {
			return mb
		}
	}
	return ""
}

// GetPost fetches and normalizes a single Weibo post via /ajax/statuses/show, expanding
// long text (outer and retweeted) when not inlined and validating returned mid consistency.
func (c *Client) GetPost(ctx context.Context, idOrMblogID string, opts ...PostOptions) (*Post, error) {
	var opt PostOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	if opt.StreamOptions.PreferredCodec == "" {
		opt.StreamOptions.PreferredCodec = c.preferredCodec()
	}
	if opt.ImageURLRewriter == nil {
		opt.ImageURLRewriter = c.imageURLRewriter
	}

	reqMid, reqMblogID, ok := parsePostIdentifier(idOrMblogID)
	if !ok {
		return nil, &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的微博编号或 mblogid",
		}
	}

	q := url.Values{}
	q.Set("id", preferredPostAPIQueryID(reqMid, reqMblogID))
	q.Set("locale", "zh-CN")
	q.Set("isGetLongText", "true")

	rawResp, err := c.doAPIRequest(ctx, apiRequestSpec{
		endpoint:      c.endpoints.StatusesShow,
		query:         q,
		referer:       contextualPostReferer(opt.AuthorUID, reqMblogID, reqMid),
		guestNoCookie: opt.UnauthenticatedCall,
	})
	if err != nil {
		return nil, err
	}

	var rp rawPost
	dec := json.NewDecoder(bytes.NewReader(rawResp.body))
	dec.UseNumber()
	if err := dec.Decode(&rp); err != nil {
		return nil, &site.Error{
			Site:     site.Weibo,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: site.SanitizeEndpoint(c.endpoints.StatusesShow),
			Message:  "解析微博详情 JSON 失败",
			Err:      err,
		}
	}

	// Consistency check (weibo.md §4.1 & M6-K07): returned idstr/mid must match requested mid.
	gotMid := rp.midString()
	if gotMid == "" || gotMid != reqMid {
		return nil, &site.Error{
			Site:     site.Weibo,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: site.SanitizeEndpoint(c.endpoints.StatusesShow),
			Message:  fmt.Sprintf("微博详情返回的编号与请求不符（期望 %s，实际 %s）", reqMid, gotMid),
		}
	}

	post, err := c.parseRawPost(&rp, opt)
	if err != nil {
		return nil, err
	}

	// When statuses/show (with isGetLongText=true) already returned full non-truncated
	// text_raw (>140 runes without truncation markers), mark LongTextFetched=true and
	// skip a redundant /ajax/statuses/longtext call.
	if post.IsLongText && !post.LongTextFetched && !needsLongTextFetchFromShow(&rp) {
		post.LongTextFetched = true
	}

	// Expand long text and enrich abbreviated retweeted_status when not inlined by isGetLongText=true.
	// Skip on UnauthenticatedCall (e.g. ACT-022 V-09 guest video probes) so unauthenticated probes
	// never leak stored cookies or fail on auth-gated endpoints.
	if !opt.UnauthenticatedCall {
		if postLongID := preferredPostAPIQueryID(post.Mid, post.MblogID); !opt.SkipLongTextFetch && needsLongTextFetchFromShow(&rp) && postLongID != "" {
			lt, ltErr := c.fetchLongTextWithQueryID(ctx, postLongID, contextualPostReferer(post.Author.UID, post.MblogID, post.Mid))
			if ltErr != nil {
				if site.IsRoundStop(ltErr) {
					return nil, ltErr
				}
			} else if lt != nil && strings.TrimSpace(lt.LongTextContent) != "" {
				c.applyLongText(post, lt, opt.ImageURLRewriter)
			}
		}

		if rp.RetweetedStatus != nil && post.Retweeted != nil && !post.Retweeted.Unavailable {
			rtLookupID := preferredPostLookupID(post.Retweeted.Mid, post.Retweeted.MblogID)
			needMedia := needsOriginMediaFetch(rp.RetweetedStatus, post.Retweeted)
			needLong := needsOriginLongTextFetch(rp.RetweetedStatus, post.Retweeted)

			// When retweeted_status omitted media/video details (e.g. pic_ids without pic_infos,
			// pic_num > len(images), mix_media_ids, or video page_info without playback_list),
			// fetch the origin post once with SkipOriginFetch:true (strictly 1-hop, zero recursion).
			if !opt.SkipOriginFetch && needMedia && rtLookupID != "" && c.canCallEndpoint(c.endpoints.StatusesShow) {
				originOpt := opt
				originOpt.SkipOriginFetch = true
				originOpt.AuthorUID = post.Retweeted.Author.UID
				enriched, oErr := c.GetPost(ctx, rtLookupID, originOpt)
				if oErr != nil {
					if site.IsRoundStop(oErr) {
						return nil, oErr
					}
				} else if enriched != nil {
					if enriched.Video == nil && post.Retweeted.Video != nil {
						enriched.Video = post.Retweeted.Video
					}
					if enriched.CanonicalURL == "" && post.Retweeted.CanonicalURL != "" {
						enriched.CanonicalURL = post.Retweeted.CanonicalURL
					}
					post.Retweeted = enriched
					post.OriginIncomplete = false
					needMedia = false
					needLong = false
				}
			}

			// Expand retweeted long post separately when not yet expanded (including >140 runes
			// where isLongText=true without inlined longText, or fallback when origin GetPost degraded).
			if rtLongID := preferredPostAPIQueryID(post.Retweeted.Mid, post.Retweeted.MblogID); !opt.SkipLongTextFetch && needLong && rtLongID != "" {
				lt, ltErr := c.fetchLongTextWithQueryID(ctx, rtLongID, contextualPostReferer(post.Retweeted.Author.UID, post.Retweeted.MblogID, post.Retweeted.Mid))
				if ltErr != nil {
					if site.IsRoundStop(ltErr) {
						return nil, ltErr
					}
				} else if lt != nil && strings.TrimSpace(lt.LongTextContent) != "" {
					c.applyLongText(post.Retweeted, lt, opt.ImageURLRewriter)
					if !needMedia {
						post.OriginIncomplete = false
					}
				}
			}
		}

		// Bounded /tv/api/component fallback when statuses/show yielded empty playback_list
		// or LegacyFallback despite having a 1034: object_id (both single-video and
		// mixed-media video slots).
		if !opt.SkipTVComponentFallback {
			var targetPost *Post
			if post.Video != nil && reVideoOID.MatchString(strings.TrimSpace(post.Video.ObjectID)) &&
				(post.Video.Selected == nil || post.Video.LegacyFallback) {
				targetPost = post
			} else if post.Video == nil && post.Retweeted != nil && !post.Retweeted.Unavailable &&
				post.Retweeted.Video != nil && reVideoOID.MatchString(strings.TrimSpace(post.Retweeted.Video.ObjectID)) &&
				(post.Retweeted.Video.Selected == nil || post.Retweeted.Video.LegacyFallback) {
				targetPost = post.Retweeted
			}
			if targetPost != nil && c.canCallEndpoint(c.endpoints.TVComponent) {
				oid := strings.TrimSpace(targetPost.Video.ObjectID)
				vr, vErr := c.GetVideo(ctx, oid, PostOptions{
					StreamOptions:           opt.StreamOptions,
					SkipHostPostLookup:      true,
					SkipTVComponentFallback: true,
				})
				if vErr != nil {
					if site.IsRoundStop(vErr) {
						return nil, vErr
					}
				} else if vr != nil && vr.Video != nil && videoAssetIsRicher(vr.Video, targetPost.Video) {
					mergeVideoAssetFallbackMeta(vr.Video, targetPost.Video, oid)
					targetPost.Video = vr.Video
					targetPost.RuleType = classifyPostRuleType(targetPost)
					if targetPost.MediaIncomplete && len(targetPost.Images) == 0 && targetPost.Video.Selected != nil {
						targetPost.MediaIncomplete = false
					}
				}
			}
			if post.Video != nil {
				post.Video.TVComponentChecked = true
			}
			if post.Retweeted != nil && post.Retweeted.Video != nil {
				post.Retweeted.Video.TVComponentChecked = true
			}
			if err := c.enrichMixedMediaVideosViaTVComponent(ctx, post, opt); err != nil {
				return nil, err
			}
			if post.Retweeted != nil && !post.Retweeted.Unavailable {
				if err := c.enrichMixedMediaVideosViaTVComponent(ctx, post.Retweeted, opt); err != nil {
					return nil, err
				}
			}
		}
	}

	return post, nil
}

// LongTextData holds the decoded payload of /ajax/statuses/longtext.
type LongTextData struct {
	LongTextContent string
	URLMappings     []URLStructItem
	rawURLStruct    []rawURLStruct
	topicCandidates []weiboTopicCandidate
}

// preferredPostLookupID returns the unambiguous internal lookup identifier for an
// already-parsed Post: prefer numeric Mid (never misparsed even when MblogID is
// all digits), falling back to MblogID only when Mid is empty.
func preferredPostLookupID(mid, mblogID string) string {
	if cleanMid := strings.TrimSpace(mid); cleanMid != "" {
		return cleanMid
	}
	return strings.TrimSpace(mblogID)
}

// preferredPostAPIQueryID selects the unambiguous `id` query parameter for Weibo
// post Ajax endpoints (/ajax/statuses/show and /ajax/statuses/longtext): prefer a
// non-all-digit mblogid (deriving one from mid when mblogid is absent), and fall
// back to numeric mid whenever the mblogid is missing or all digits.
func preferredPostAPIQueryID(mid, mblogID string) string {
	cleanMblog := strings.TrimSpace(mblogID)
	cleanMid := strings.TrimSpace(mid)
	if cleanMblog != "" && !rePureDigits.MatchString(cleanMblog) {
		return cleanMblog
	}
	if cleanMid != "" {
		if cleanMblog == "" && reMidDigits.MatchString(cleanMid) {
			if mb, err := MidToMblogID(cleanMid); err == nil && mb != "" && !rePureDigits.MatchString(mb) {
				return mb
			}
		}
		return cleanMid
	}
	return cleanMblog
}

// contextualPostReferer returns a browser-like Referer URL for a Weibo post API request:
// https://weibo.com/<uid>/<mblogid> when both are known (falling back to numeric mid
// if mblogid is all digits), https://weibo.com/detail/<mid> when only mid is known,
// else DefaultReferer ("https://weibo.com/").
func contextualPostReferer(uid, mblogID, mid string) string {
	cleanUID := strings.TrimSpace(uid)
	cleanMblog := strings.TrimSpace(mblogID)
	cleanMid := strings.TrimSpace(mid)
	if cleanUID != "" && !strings.ContainsAny(cleanUID, "/?# \t\r\n") {
		if cleanMblog != "" && !rePureDigits.MatchString(cleanMblog) && !strings.ContainsAny(cleanMblog, "/?# \t\r\n") {
			return "https://weibo.com/" + cleanUID + "/" + cleanMblog
		}
		if cleanMid != "" && !strings.ContainsAny(cleanMid, "/?# \t\r\n") {
			return "https://weibo.com/" + cleanUID + "/" + cleanMid
		}
		if cleanMblog != "" && !strings.ContainsAny(cleanMblog, "/?# \t\r\n") {
			return "https://weibo.com/" + cleanUID + "/" + cleanMblog
		}
	}
	if cleanMid != "" && !strings.ContainsAny(cleanMid, "/?# \t\r\n") {
		return "https://weibo.com/detail/" + cleanMid
	}
	return DefaultReferer
}

// GetLongText fetches full text for a long Weibo post via GET /ajax/statuses/longtext?id=<mblogid>.
func (c *Client) GetLongText(ctx context.Context, mblogIDOrMid string) (*LongTextData, error) {
	if strings.TrimSpace(mblogIDOrMid) == "" {
		return nil, &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindBadRequest,
			Message: "缺少长微博编号",
		}
	}
	reqMid, reqMblogID, ok := parsePostIdentifier(mblogIDOrMid)
	if !ok {
		return nil, &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的微博编号或 mblogid",
		}
	}
	return c.fetchLongTextWithQueryID(ctx, preferredPostAPIQueryID(reqMid, reqMblogID), contextualPostReferer("", reqMblogID, reqMid))
}

func (c *Client) fetchLongTextWithQueryID(ctx context.Context, queryID, referer string) (*LongTextData, error) {
	id := strings.TrimSpace(queryID)
	if id == "" {
		return nil, &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindBadRequest,
			Message: "缺少长微博编号",
		}
	}
	if strings.TrimSpace(referer) == "" {
		referer = DefaultReferer
	}

	q := url.Values{}
	q.Set("id", id)
	rawResp, err := c.doAPIRequest(ctx, apiRequestSpec{
		endpoint: c.endpoints.StatusesLong,
		query:    q,
		referer:  referer,
	})
	if err != nil {
		return nil, err
	}

	var env struct {
		OK   int          `json:"ok"`
		Data *rawLongText `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(rawResp.body))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return nil, &site.Error{
			Site:     site.Weibo,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: site.SanitizeEndpoint(c.endpoints.StatusesLong),
			Message:  "解析长微博正文 JSON 失败",
			Err:      err,
		}
	}
	if env.Data == nil {
		return nil, &site.Error{
			Site:     site.Weibo,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: site.SanitizeEndpoint(c.endpoints.StatusesLong),
			Message:  "长微博接口响应缺少 data 字段",
		}
	}
	return &LongTextData{
		LongTextContent: strings.TrimSpace(env.Data.LongTextContent),
		URLMappings:     parseURLStruct(env.Data.URLStruct, c.allowLocalhost),
		rawURLStruct:    env.Data.URLStruct,
		topicCandidates: parseWeiboTopicAndTagStructs(env.Data.TopicStruct, env.Data.TagStruct, c.allowLocalhost),
	}, nil
}

// EnrichLongText expands missing long text on a mymblog Post (and its retweeted
// origin when applicable) by calling ONLY /ajax/statuses/longtext without issuing
// a redundant /ajax/statuses/show request.
func (c *Client) EnrichLongText(ctx context.Context, post Post) (Post, error) {
	if post.IsLongText && !post.LongTextFetched {
		if id := preferredPostAPIQueryID(post.Mid, post.MblogID); id != "" {
			lt, err := c.fetchLongTextWithQueryID(ctx, id, contextualPostReferer(post.Author.UID, post.MblogID, post.Mid))
			if err != nil {
				return post, err
			}
			if lt != nil && strings.TrimSpace(lt.LongTextContent) != "" {
				c.applyLongText(&post, lt, c.imageURLRewriter)
			}
		}
	}

	if post.Retweeted != nil && !post.Retweeted.Unavailable && post.Retweeted.IsLongText && !post.Retweeted.LongTextFetched {
		rtCopy := *post.Retweeted
		post.Retweeted = &rtCopy
		if rtID := preferredPostAPIQueryID(rtCopy.Mid, rtCopy.MblogID); rtID != "" {
			lt, err := c.fetchLongTextWithQueryID(ctx, rtID, contextualPostReferer(rtCopy.Author.UID, rtCopy.MblogID, rtCopy.Mid))
			if err != nil {
				return post, err
			}
			if lt != nil && strings.TrimSpace(lt.LongTextContent) != "" {
				c.applyLongText(post.Retweeted, lt, c.imageURLRewriter)
				if !post.Retweeted.MediaIncomplete {
					post.OriginIncomplete = false
				}
			}
		}
	}

	return post, nil
}

// GetVideo resolves an independent video page (1034:<media_id>) via POST /tv/api/component?page=/tv/show/<oid>.
// When the component returns a valid host post mid and SkipHostPostLookup is false, it normalizes
// onto the host post via GetPost; otherwise it returns the standalone video streams.
func (c *Client) GetVideo(ctx context.Context, oid string, opts ...PostOptions) (*VideoPageResult, error) {
	var opt PostOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	if opt.StreamOptions.PreferredCodec == "" {
		opt.StreamOptions.PreferredCodec = c.preferredCodec()
	}

	oid = strings.TrimSpace(oid)
	if decoded, err := url.QueryUnescape(oid); err == nil {
		oid = strings.TrimSpace(decoded)
	}
	if !reVideoOID.MatchString(oid) {
		return nil, &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的微博视频对象编号（需为 1034:...）",
		}
	}

	pagePath := "/tv/show/" + oid
	q := url.Values{}
	q.Set("page", pagePath)

	payloadBytes, _ := json.Marshal(map[string]any{
		"Component_Play_Playinfo": map[string]string{
			"oid": oid,
		},
	})
	form := url.Values{}
	form.Set("data", string(payloadBytes))

	rawResp, err := c.doAPIRequest(ctx, apiRequestSpec{
		method:        http.MethodPost,
		endpoint:      c.endpoints.TVComponent,
		query:         q,
		formBody:      form.Encode(),
		contentType:   "application/x-www-form-urlencoded",
		referer:       "https://weibo.com" + pagePath,
		origin:        DefaultOrigin,
		pageReferer:   pagePath,
		guestNoCookie: opt.UnauthenticatedCall,
	})
	if err != nil {
		return nil, err
	}

	var env struct {
		Code json.RawMessage `json:"code"`
		Data *struct {
			PlayInfo *struct {
				Mid        json.RawMessage   `json:"mid"`
				Title      string            `json:"title"`
				Text       string            `json:"text"`
				Author     string            `json:"author"`
				AuthorID   json.RawMessage   `json:"author_id"`
				CoverImage string            `json:"cover_image"`
				Duration   json.RawMessage   `json:"duration"`
				URLs       map[string]string `json:"urls"`
				StreamHD   string            `json:"stream_url_hd"`
				StreamURL  string            `json:"stream_url"`
			} `json:"Component_Play_Playinfo"`
		} `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(rawResp.body))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return nil, &site.Error{
			Site:     site.Weibo,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: site.SanitizeEndpoint(c.endpoints.TVComponent),
			Message:  "解析微博视频组件 JSON 失败",
			Err:      err,
		}
	}
	if env.Data == nil || env.Data.PlayInfo == nil {
		return nil, &site.Error{
			Site:     site.Weibo,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: site.SanitizeEndpoint(c.endpoints.TVComponent),
			Message:  "微博视频组件响应缺少 Component_Play_Playinfo",
		}
	}

	pi := env.Data.PlayInfo
	hostMid := strings.TrimSpace(rawNumberOrString(pi.Mid))
	if !reMidDigits.MatchString(hostMid) {
		hostMid = ""
	}
	authorUID := strings.TrimSpace(rawNumberOrString(pi.AuthorID))
	if norm, nErr := site.NormalizeUID(site.Weibo, authorUID); nErr == nil {
		authorUID = norm
	}

	title := strings.TrimSpace(pi.Title)
	if title == "" {
		title = strings.TrimSpace(pi.Text)
	}
	coverURL := allowedWeiboMediaCoverURL(pi.CoverImage, c.allowLocalhost)
	durSec := int(parseJSONFloat64(pi.Duration) + 0.5)

	compSel := parseComponentVideoStreamsWithDetails(pi.URLs, pi.StreamHD, pi.StreamURL, durSec, opt.StreamOptions, c.allowLocalhost)
	streams, skippedHLS := compSel.streams, compSel.skippedHLS
	var videoAsset *VideoAsset
	if len(streams) > 0 {
		sel := streams[0]
		videoAsset = &VideoAsset{
			ObjectID:       oid,
			Title:          title,
			DurationSec:    durSec,
			PublicCoverURL: SafePublicImageURL(coverURL),
			CoverURL:       coverURL,
			Selected:       &sel,
			Streams:        streams,
		}
	} else if skippedHLS {
		videoAsset = &VideoAsset{
			ObjectID:       oid,
			Title:          title,
			DurationSec:    durSec,
			PublicCoverURL: SafePublicImageURL(coverURL),
			CoverURL:       coverURL,
			HLSOnly:        true,
			HLSURLs:        append([]string(nil), compSel.hlsURLs...),
		}
	}

	result := &VideoPageResult{
		ObjectID:     oid,
		HostMid:      hostMid,
		Title:        title,
		AuthorUID:    authorUID,
		AuthorName:   strings.TrimSpace(pi.Author),
		Video:        videoAsset,
		CanonicalURL: "https://weibo.com/tv/show/" + oid,
	}

	// Normalize to host post when host mid is returned (weibo.md §4.5 #5 & M6-K07).
	if hostMid != "" && !opt.SkipHostPostLookup && c.canCallEndpoint(c.endpoints.StatusesShow) {
		hostOpt := opt
		hostOpt.SkipTVComponentFallback = true
		hostPost, pErr := c.GetPost(ctx, hostMid, hostOpt)
		if pErr != nil {
			if site.IsRoundStop(pErr) {
				return nil, pErr
			}
			// Host post deleted/forbidden -> gracefully keep standalone video result.
		} else if hostPost != nil {
			if videoAsset != nil && (hostPost.Video == nil || videoAssetIsRicher(videoAsset, hostPost.Video)) {
				mergeVideoAssetFallbackMeta(videoAsset, hostPost.Video, oid)
				hostPost.Video = videoAsset
				hostPost.RuleType = classifyPostRuleType(hostPost)
				if hostPost.MediaIncomplete && len(hostPost.Images) == 0 && hostPost.Video.Selected != nil {
					hostPost.MediaIncomplete = false
				}
			} else if hostPost.Video != nil {
				if hostPost.Video.ObjectID == "" {
					hostPost.Video.ObjectID = oid
				}
				if hostPost.Video.AudioOnly {
					result.Video = hostPost.Video
				}
			}
			result.HostPost = hostPost
			if hostPost.CanonicalURL != "" {
				result.CanonicalURL = hostPost.CanonicalURL
			}
		}
	}

	if result.HostPost == nil && result.Video == nil {
		return nil, &site.Error{
			Site:     site.Weibo,
			Kind:     site.ErrKindUnavailable,
			Endpoint: site.SanitizeEndpoint(c.endpoints.TVComponent),
			Message:  "该微博视频未提供可播放的视频流",
		}
	}
	return result, nil
}

// ParseRawPostJSON decodes a raw Weibo post JSON object (from statuses/show, mymblog, or favorites)
// into a normalized Post. Exposed for reuse by tools/actcheck and unit tests.
func (c *Client) ParseRawPostJSON(rawJSON []byte, opts ...PostOptions) (*Post, error) {
	var opt PostOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	if opt.StreamOptions.PreferredCodec == "" {
		opt.StreamOptions.PreferredCodec = c.preferredCodec()
	}
	if opt.ImageURLRewriter == nil {
		opt.ImageURLRewriter = c.imageURLRewriter
	}
	var rp rawPost
	dec := json.NewDecoder(bytes.NewReader(rawJSON))
	dec.UseNumber()
	if err := dec.Decode(&rp); err != nil {
		return nil, &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindSchemaChanged,
			Message: "解析微博对象 JSON 失败",
			Err:     err,
		}
	}
	return c.parseRawPost(&rp, opt)
}

func (c *Client) parseRawPost(rp *rawPost, opt PostOptions) (*Post, error) {
	if rp == nil {
		return nil, &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindSchemaChanged,
			Message: "微博对象为空",
		}
	}
	return c.parseRawPostInternal(rp, opt, false)
}

func (c *Client) parseRawPostInternal(rp *rawPost, opt PostOptions, isRetweetChild bool) (*Post, error) {
	if isRetweetChild && isUnavailableRetweetOrigin(rp) {
		_, uKind, reason, _ := classifyWeiboUnavailable(rp)
		if reason == "" {
			reason = extractUnavailableRetweetReason(rp)
		}
		if uKind == "" {
			uKind = site.ErrKindUnavailable
		}
		return &Post{
			Mid:               rp.midString(),
			MblogID:           rp.mblogIDString(),
			Unavailable:       true,
			UnavailableKind:   uKind,
			UnavailableReason: reason,
			RuleType:          RuleTypeWord,
			Visible:           VisibilityInfo{Type: 0, Label: "不可见"},
		}, nil
	}

	mid := rp.midString()
	mblogID := rp.mblogIDString()
	if mid == "" && mblogID != "" {
		if m, err := MblogIDToMid(mblogID); err == nil {
			mid = m
		}
	}
	if mid == "" && !isRetweetChild {
		return nil, &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindSchemaChanged,
			Message: "微博对象缺少有效的 idstr/mid",
		}
	}

	author := rp.User.toAuthorSummary(c.allowLocalhost)
	createdTs := parseWeiboCreatedAt(rp.CreatedAt)

	isLongText := parseJSONBoolOrInt(rp.IsLongText)
	urlMappings := parseURLStruct(rp.URLStruct, c.allowLocalhost)
	topicCandidates := parseWeiboTopicAndTagStructs(rp.TopicStruct, rp.TagStruct, c.allowLocalhost)
	textRaw := strings.TrimSpace(rp.TextRaw)
	longTextFetched := false
	if rp.LongText != nil && strings.TrimSpace(rp.LongText.LongTextContent) != "" {
		textRaw = strings.TrimSpace(rp.LongText.LongTextContent)
		longTextFetched = true
		if len(rp.LongText.URLStruct) > 0 {
			urlMappings = mergeURLMappings(urlMappings, parseURLStruct(rp.LongText.URLStruct, c.allowLocalhost))
		}
		topicCandidates = mergeWeiboTopicCandidates(topicCandidates, parseWeiboTopicAndTagStructs(rp.LongText.TopicStruct, rp.LongText.TagStruct, c.allowLocalhost))
	}
	if textRaw == "" && strings.TrimSpace(rp.Text) != "" {
		textRaw = stripHTMLText(rp.Text)
	}
	displayText, postLinks := extractWeiboTextAndLinksWithTopics(rp.Text, textRaw, urlMappings, topicCandidates, c.allowLocalhost)

	oriMid := strings.TrimSpace(rawNumberOrString(rp.OriMid))
	isFastRetweet := oriMid != "" && oriMid != "0"

	isTop := parseJSONBoolOrInt(rp.IsTop) ||
		parseJSONInt64(rp.MblogType) == 2 ||
		(rp.Title != nil && strings.TrimSpace(rp.Title.Text) == "置顶") ||
		strings.HasPrefix(strings.ToLower(strings.TrimSpace(rp.ProfileTypeID)), "proweibotop")

	vis := parseVisibility(rp.Visible)

	// Parse images / mixed media strictly in mix_media_info.items or pic_ids order (weibo.md §4.4),
	// falling back to pics / pic_ids / pic_urls / legacy pic fields when pic_infos is omitted (e.g. all_fav).
	images, mediaItemsIncomplete := c.parsePostMediaItemsWithMeta(rp, opt)
	inlineStructs := rp.URLStruct
	if rp.LongText != nil && len(rp.LongText.URLStruct) > 0 {
		combined := make([]rawURLStruct, 0, len(rp.URLStruct)+len(rp.LongText.URLStruct))
		combined = append(combined, rp.URLStruct...)
		combined = append(combined, rp.LongText.URLStruct...)
		inlineStructs = combined
	}
	if inlineImgs := c.extractURLStructInlineImages(inlineStructs, opt.ImageURLRewriter); len(inlineImgs) > 0 {
		images = appendUniqueImageAssets(images, inlineImgs)
	}

	// Parse page_info as either downloadable video OR degraded rich card (weibo.md §4.5, §4.6).
	video, card := c.parsePageInfo(rp.PageInfo, opt.StreamOptions)

	// If mix_media_info had only 1 item and it is a video (0 images), promote to single Video for §13.1 #4.
	if video == nil && len(images) == 1 && images[0].Kind == MediaKindVideo {
		video = videoAssetFromImageAsset(images[0])
		images = nil
	}

	var retweeted *Post
	if rp.RetweetedStatus != nil && !isRetweetChild {
		rt, rtErr := c.parseRawPostInternal(rp.RetweetedStatus, opt, true)
		if rtErr == nil {
			retweeted = rt
		}
	}

	// Normalize outer-hoisted retweet video onto retweeted_status (weibo.md §4.3):
	// Weibo often attaches the retweeted video's page_info on the outer status (or on both).
	// Keep the richer video on retweeted and clear the outer duplicate so detail/feed UI never
	// misplaces or duplicates it.
	if retweeted != nil && !retweeted.Unavailable {
		if video != nil {
			if retweeted.Video == nil || videoAssetIsRicher(video, retweeted.Video) {
				retweeted.Video = video
				if video.Selected == nil && !video.HLSOnly {
					retweeted.MediaIncomplete = true
				}
			}
			video = nil
		}
		if card != nil && retweeted.Card != nil && card.ObjectID != "" && card.ObjectID == retweeted.Card.ObjectID {
			card = nil
		}
	}

	mediaIncomplete := mediaItemsIncomplete || (video != nil && video.Selected == nil && !video.HLSOnly)
	originIncomplete := false
	if rp.RetweetedStatus != nil && retweeted != nil && !retweeted.Unavailable {
		originIncomplete = needsOriginPostFetch(rp.RetweetedStatus, retweeted)
	}

	post := &Post{
		Mid:              mid,
		MblogID:          mblogID,
		Author:           author,
		CreatedAt:        createdTs,
		CreatedAtRaw:     strings.TrimSpace(rp.CreatedAt),
		Text:             displayText,
		TextRaw:          textRaw,
		IsLongText:       isLongText,
		LongTextFetched:  longTextFetched,
		Source:           stripHTMLText(rp.Source),
		RegionName:       strings.TrimSpace(rp.RegionName),
		EditCount:        parseJSONInt(rp.EditCount),
		IsTop:            isTop,
		IsRetweet:        retweeted != nil || isFastRetweet,
		IsFastRetweet:    isFastRetweet,
		OriMid:           oriMid,
		Retweeted:        retweeted,
		MediaIncomplete:  mediaIncomplete,
		OriginIncomplete: originIncomplete,
		Visible:          vis,
		Images:           images,
		Video:            video,
		Card:             card,
		Stats: PostStats{
			RepostsCount:   parseJSONInt64(rp.RepostsCount),
			CommentsCount:  parseJSONInt64(rp.CommentsCount),
			AttitudesCount: parseJSONInt64(rp.AttitudesCount),
		},
		Links:           postLinks,
		URLMappings:     urlMappings,
		CanonicalURL:    canonicalPostURL(author.UID, mid, mblogID),
		rawHTML:         rp.Text,
		topicCandidates: topicCandidates,
	}
	post.RuleType = classifyPostRuleType(post)
	return post, nil
}

// EffectiveMedia returns the deduplicated media (images + optional standalone video) across the
// outer post and its retweeted_status (weibo.md §4.3: deduplicate by pic_id and object_id).
// Each returned ImageAsset carries FromOrigin indicating outer vs retweeted ownership.
func (p *Post) EffectiveMedia() ([]ImageAsset, *VideoAsset) {
	imgs, vid, _ := p.EffectiveMediaWithOrigin()
	return imgs, vid
}

// EffectiveMediaWithOrigin returns deduplicated media plus whether a standalone video belongs to
// the retweeted origin post.
func (p *Post) EffectiveMediaWithOrigin() ([]ImageAsset, *VideoAsset, bool) {
	if p == nil {
		return nil, nil, false
	}
	var images []ImageAsset
	seenPic := make(map[string]bool)
	seenObj := make(map[string]bool)

	addImages := func(list []ImageAsset, fromOrigin bool) {
		for _, img := range list {
			if img.PicID != "" && seenPic[img.PicID] {
				continue
			}
			if img.ObjectID != "" && seenObj[img.ObjectID] {
				continue
			}
			if img.PicID != "" {
				seenPic[img.PicID] = true
			}
			if img.ObjectID != "" {
				seenObj[img.ObjectID] = true
			}
			copied := img
			copied.Index = len(images) + 1
			copied.FromOrigin = fromOrigin
			images = append(images, copied)
		}
	}

	addImages(p.Images, false)
	if p.Retweeted != nil && !p.Retweeted.Unavailable {
		addImages(p.Retweeted.Images, true)
	}

	var video *VideoAsset
	videoFromOrigin := false
	if p.Video != nil && (p.Video.Selected != nil || p.Video.HLSOnly) {
		if p.Video.ObjectID == "" || !seenObj[p.Video.ObjectID] {
			video = p.Video
			if p.Video.ObjectID != "" {
				seenObj[p.Video.ObjectID] = true
			}
		}
	}
	if video == nil && p.Retweeted != nil && !p.Retweeted.Unavailable && p.Retweeted.Video != nil && (p.Retweeted.Video.Selected != nil || p.Retweeted.Video.HLSOnly) {
		if p.Retweeted.Video.ObjectID == "" || !seenObj[p.Retweeted.Video.ObjectID] {
			video = p.Retweeted.Video
			videoFromOrigin = true
		}
	}

	// If a post has BOTH images and a standalone video (e.g. outer comment image + origin video),
	// keep them consistent: append the video into images so image_note preserves every asset and
	// preserves whether the video came from the retweeted origin!
	if len(images) > 0 && video != nil && (video.Selected != nil || video.HLSOnly) {
		promoted := ImageAsset{
			Index:            len(images) + 1,
			ObjectID:         video.ObjectID,
			Kind:             MediaKindVideo,
			FromOrigin:       videoFromOrigin,
			DurationSec:      video.DurationSec,
			PublicPreviewURL: video.PublicCoverURL,
			URL:              video.CoverURL,
			HLSOnly:          video.HLSOnly,
			HLSURLs:          append([]string(nil), video.HLSURLs...),
		}
		if video.Selected != nil {
			sel := *video.Selected
			promoted.Width = sel.Width
			promoted.Height = sel.Height
			promoted.MotionURL = sel.URL
			promoted.MotionFallbackURLs = append([]string(nil), sel.FallbackURLs...)
			promoted.VideoStream = &sel
			promoted.HLSOnly = false
			promoted.HLSURLs = nil
		}
		images = append(images, promoted)
		video = nil
		videoFromOrigin = false
	}

	return images, video, videoFromOrigin
}

func videoAssetIsRicher(cand, cur *VideoAsset) bool {
	if cur == nil {
		return cand != nil
	}
	if cand == nil {
		return false
	}
	if cur.Selected == nil {
		if cand.Selected != nil {
			return true
		}
		if !cur.HLSOnly && cand.HLSOnly {
			return true
		}
		if cur.HLSOnly && !cand.HLSOnly {
			return false
		}
		if len(cur.HLSURLs) == 0 && len(cand.HLSURLs) > 0 {
			return true
		}
		if len(cur.HLSURLs) > 0 && len(cand.HLSURLs) == 0 {
			return false
		}
		return cur.CoverURL == "" && cand.CoverURL != ""
	}
	if cand.Selected == nil {
		return false
	}
	if cur.AudioOnly && !cur.LegacyFallback && cand.Selected.Width == 0 && cand.Selected.Height == 0 && strings.TrimSpace(cand.Selected.VideoCodec) == "" {
		return false
	}
	if cur.AudioOnly && !cand.AudioOnly {
		return true
	}
	if !cur.AudioOnly && cand.AudioOnly {
		return false
	}
	if cand.Selected.ShortEdge != cur.Selected.ShortEdge {
		return cand.Selected.ShortEdge > cur.Selected.ShortEdge
	}
	if cur.LegacyFallback && !cand.LegacyFallback {
		return true
	}
	if !cur.LegacyFallback && cand.LegacyFallback {
		return false
	}
	candDR := dynamicRangeRank(cand.Selected.DynamicRange)
	curDR := dynamicRangeRank(cur.Selected.DynamicRange)
	if candDR != curDR {
		return candDR > curDR
	}
	if cand.Selected.FPS != cur.Selected.FPS {
		return cand.Selected.FPS > cur.Selected.FPS
	}
	if cand.Selected.Bitrate > 0 && cur.Selected.Bitrate > 0 && cand.Selected.Bitrate != cur.Selected.Bitrate {
		return cand.Selected.Bitrate > cur.Selected.Bitrate
	}
	return len(cand.Streams) > len(cur.Streams)
}

func mergeVideoAssetFallbackMeta(dst, src *VideoAsset, oid string) {
	if dst == nil {
		return
	}
	if dst.ObjectID == "" {
		if src != nil && src.ObjectID != "" {
			dst.ObjectID = src.ObjectID
		} else {
			dst.ObjectID = oid
		}
	}
	if src == nil {
		return
	}
	if dst.Title == "" {
		dst.Title = src.Title
	}
	if dst.DurationSec == 0 {
		dst.DurationSec = src.DurationSec
	}
	if dst.CoverURL == "" {
		dst.CoverURL = src.CoverURL
	}
	if dst.PublicCoverURL == "" {
		dst.PublicCoverURL = src.PublicCoverURL
	}
	if dst.Selected == nil && len(dst.HLSURLs) == 0 && len(src.HLSURLs) > 0 {
		dst.HLSURLs = append([]string(nil), src.HLSURLs...)
	}
}

func videoAssetFromImageAsset(item ImageAsset) *VideoAsset {
	video := &VideoAsset{
		ObjectID:           item.ObjectID,
		DurationSec:        item.DurationSec,
		PublicCoverURL:     item.PublicPreviewURL,
		CoverURL:           item.URL,
		HLSOnly:            item.HLSOnly,
		HLSURLs:            append([]string(nil), item.HLSURLs...),
		LegacyFallback:     item.LegacyFallback,
		TVComponentChecked: item.TVComponentChecked,
	}
	if item.VideoStream != nil {
		sel := *item.VideoStream
		video.Selected = &sel
		video.Streams = []VideoStream{sel}
		video.AudioOnly = sel.AudioOnly
		video.HLSURLs = nil
	}
	return video
}

func applyVideoAssetToImageAsset(img *ImageAsset, va *VideoAsset) {
	if img == nil || va == nil {
		return
	}
	img.HLSOnly = va.HLSOnly
	img.LegacyFallback = va.LegacyFallback
	if va.Selected != nil {
		img.HLSURLs = nil
		sel := *va.Selected
		img.VideoStream = &sel
		img.MotionURL = sel.URL
		img.MotionFallbackURLs = append([]string(nil), sel.FallbackURLs...)
		if sel.Width > 0 {
			img.Width = sel.Width
		}
		if sel.Height > 0 {
			img.Height = sel.Height
		}
		if sel.DurationSec > 0 {
			img.DurationSec = sel.DurationSec
		}
	} else if len(va.HLSURLs) > 0 {
		img.HLSURLs = append([]string(nil), va.HLSURLs...)
	}
	if img.DurationSec == 0 && va.DurationSec > 0 {
		img.DurationSec = va.DurationSec
	}
	if img.URL == "" && va.CoverURL != "" {
		img.URL = va.CoverURL
	}
	if img.PublicPreviewURL == "" && va.PublicCoverURL != "" {
		img.PublicPreviewURL = va.PublicCoverURL
	}
}

func postMediaStillIncomplete(p *Post) bool {
	if p == nil {
		return false
	}
	if p.Video != nil && p.Video.Selected == nil && !p.Video.HLSOnly {
		return true
	}
	for _, img := range p.Images {
		switch img.Kind {
		case MediaKindVideo:
			if img.VideoStream == nil && !img.HLSOnly {
				return true
			}
		case MediaKindLivePhoto:
			if strings.TrimSpace(img.URL) == "" || strings.TrimSpace(img.MotionURL) == "" {
				return true
			}
		default:
			if strings.TrimSpace(img.URL) == "" {
				return true
			}
		}
	}
	return false
}

func (c *Client) enrichMixedMediaVideosViaTVComponent(ctx context.Context, target *Post, opt PostOptions) error {
	if target == nil || len(target.Images) == 0 {
		return nil
	}
	enrichedAny := false
	for i := range target.Images {
		img := &target.Images[i]
		if img.Kind != MediaKindVideo {
			continue
		}
		oid := strings.TrimSpace(img.ObjectID)
		if reVideoOID.MatchString(oid) && (img.VideoStream == nil || img.LegacyFallback) && c.canCallEndpoint(c.endpoints.TVComponent) {
			curAsset := videoAssetFromImageAsset(*img)
			vr, vErr := c.GetVideo(ctx, oid, PostOptions{
				StreamOptions:           opt.StreamOptions,
				SkipHostPostLookup:      true,
				SkipTVComponentFallback: true,
			})
			if vErr != nil {
				if site.IsRoundStop(vErr) {
					return vErr
				}
			} else if vr != nil && vr.Video != nil && videoAssetIsRicher(vr.Video, curAsset) {
				mergeVideoAssetFallbackMeta(vr.Video, curAsset, oid)
				applyVideoAssetToImageAsset(img, vr.Video)
				enrichedAny = true
			}
		}
		img.TVComponentChecked = true
	}
	if enrichedAny && target.MediaIncomplete && !postMediaStillIncomplete(target) {
		target.MediaIncomplete = false
	}
	return nil
}

func rawPageInfoLooksLikeVideo(pi *rawPageInfo) bool {
	if pi == nil {
		return false
	}
	objType := strings.ToLower(strings.TrimSpace(pi.ObjectType))
	pageType := strings.ToLower(strings.TrimSpace(rawNumberOrString(pi.Type)))
	if objType == "live" || pageType == "live" || (pi.MediaInfo != nil && parseJSONInt64(pi.MediaInfo.LiveStatus) == 1) {
		return false
	}
	if pageType == "5" || objType == "movie" {
		return false
	}
	if objType == "video" || pageType == "11" || pageType == "video" {
		return true
	}
	if reVideoOID.MatchString(strings.TrimSpace(pi.ObjectID)) {
		return true
	}
	return pi.MediaInfo != nil && len(pi.MediaInfo.PlaybackList) > 0
}

func rawURLStructLooksLikeVideo(items []rawURLStruct) bool {
	for _, it := range items {
		if strings.EqualFold(strings.TrimSpace(it.ObjectType), "video") {
			return true
		}
		if strings.Contains(strings.ToLower(it.URLTypePic), "video") {
			return true
		}
		for _, u := range []string{it.LongURL, it.OriURL} {
			lower := strings.ToLower(strings.TrimSpace(u))
			if strings.Contains(lower, "video.weibo.com") || strings.Contains(lower, "/tv/show/1034:") || strings.Contains(lower, "1034:") {
				return true
			}
		}
	}
	return false
}

// needsOriginMediaFetch reports whether an embedded retweeted_status is missing images, mixed-media
// items, or video playback streams and requires a single statuses/show fetch on the origin post.
func needsOriginMediaFetch(rpRT *rawPost, parsedRT *Post) bool {
	if rpRT == nil || parsedRT == nil || parsedRT.Unavailable {
		return false
	}
	if strings.TrimSpace(parsedRT.Mid) == "" && strings.TrimSpace(parsedRT.MblogID) == "" {
		return false
	}
	if parsedRT.MediaIncomplete {
		return true
	}
	picNum := parseJSONInt(rpRT.PicNum)
	if len(rpRT.PicIDs) > len(parsedRT.Images) || picNum > len(parsedRT.Images) {
		return true
	}
	if len(rpRT.MixMediaIDs) > len(parsedRT.Images) {
		return true
	}
	if parsedRT.Video == nil || (parsedRT.Video.Selected == nil && !parsedRT.Video.HLSOnly) {
		if parsedRT.Video != nil && parsedRT.Video.Selected == nil && !parsedRT.Video.HLSOnly {
			return true
		}
		if parsedRT.Card == nil && rpRT.PageInfo != nil && rawPageInfoLooksLikeVideo(rpRT.PageInfo) {
			return true
		}
		if len(parsedRT.Images) == 0 && rawURLStructLooksLikeVideo(rpRT.URLStruct) {
			return true
		}
	}
	return false
}

// needsOriginLongTextFetch reports whether an embedded retweeted_status marks isLongText=true
// without inlined longText (even when text_raw exceeds 140 runes).
func needsOriginLongTextFetch(rpRT *rawPost, parsedRT *Post) bool {
	if rpRT == nil || parsedRT == nil || parsedRT.Unavailable || parsedRT.LongTextFetched {
		return false
	}
	if !parseJSONBoolOrInt(rpRT.IsLongText) {
		return false
	}
	return rpRT.LongText == nil || strings.TrimSpace(rpRT.LongText.LongTextContent) == ""
}

// needsOriginPostFetch reports whether an embedded retweeted_status is incomplete in text or media.
func needsOriginPostFetch(rpRT *rawPost, parsedRT *Post) bool {
	return needsOriginMediaFetch(rpRT, parsedRT) || needsOriginLongTextFetch(rpRT, parsedRT)
}

func classifyPostRuleType(p *Post) string {
	if p == nil {
		return RuleTypeWord
	}
	// Rule per weibo.md §13.1 #4:
	// 1. retweeted_status or ori_mid -> forward
	// 2. images (including mixed media) -> draw
	// 3. sole media is a single video -> video
	// 4. otherwise (pure text or only degraded cards) -> word
	if p.IsRetweet || p.IsFastRetweet || p.Retweeted != nil || p.OriMid != "" {
		return RuleTypeForward
	}
	if len(p.Images) > 0 {
		return RuleTypeDraw
	}
	if p.Video != nil {
		return RuleTypeVideo
	}
	return RuleTypeWord
}

// needsLongTextFetchFromShow reports whether a /ajax/statuses/show?isGetLongText=true
// response still needs a separate /ajax/statuses/longtext fetch. Unlike mymblog list
// payloads, statuses/show with isGetLongText=true often returns the complete >140-rune
// text directly in text_raw while leaving a stale continue_tag object; checking for
// explicit truncation markers avoids a redundant /ajax/statuses/longtext call.
func needsLongTextFetchFromShow(rp *rawPost) bool {
	if rp == nil || !parseJSONBoolOrInt(rp.IsLongText) {
		return false
	}
	if rp.LongText != nil && strings.TrimSpace(rp.LongText.LongTextContent) != "" {
		return false
	}
	if strings.Contains(rp.Text, `class="expand"`) || strings.Contains(rp.Text, ">展开<") || strings.Contains(rp.Text, "展开全文") {
		return true
	}
	trimmed := strings.TrimSpace(rp.TextRaw)
	if trimmed == "" || strings.HasSuffix(trimmed, "...") || strings.HasSuffix(trimmed, "…") || strings.HasSuffix(trimmed, "全文") || strings.HasSuffix(trimmed, "展开") {
		return true
	}
	return utf8.RuneCountInString(trimmed) <= 140
}

func needsLongTextFetch(rp *rawPost) bool {
	if rp == nil || !parseJSONBoolOrInt(rp.IsLongText) {
		return false
	}
	if rp.LongText != nil && strings.TrimSpace(rp.LongText.LongTextContent) != "" {
		return false
	}
	if !isJSONNull(rp.ContinueTag) {
		return true
	}
	if strings.Contains(rp.Text, `class="expand"`) || strings.Contains(rp.Text, ">展开<") || strings.Contains(rp.Text, "展开全文") {
		return true
	}
	trimmed := strings.TrimSpace(rp.TextRaw)
	if trimmed == "" || strings.HasSuffix(trimmed, "...") || strings.HasSuffix(trimmed, "…") || strings.HasSuffix(trimmed, "全文") {
		return true
	}
	// A Weibo long post exceeds 140 characters; if text_raw is still <= 140 runes, assume truncated.
	return utf8.RuneCountInString(trimmed) <= 140
}

func (c *Client) applyLongText(post *Post, lt *LongTextData, rewriter func(picID, rawURL string) (string, bool)) {
	if post == nil || lt == nil || lt.LongTextContent == "" {
		return
	}
	post.TextRaw = lt.LongTextContent
	post.URLMappings = mergeURLMappings(post.URLMappings, lt.URLMappings)
	post.topicCandidates = mergeWeiboTopicCandidates(post.topicCandidates, lt.topicCandidates)
	post.Text, post.Links = extractWeiboTextAndLinksWithTopics(post.rawHTML, post.TextRaw, post.URLMappings, post.topicCandidates, c.allowLocalhost)
	post.LongTextFetched = true
	if len(lt.rawURLStruct) > 0 {
		if inlineImgs := c.extractURLStructInlineImages(lt.rawURLStruct, rewriter); len(inlineImgs) > 0 {
			post.Images = appendUniqueImageAssets(post.Images, inlineImgs)
			post.RuleType = classifyPostRuleType(post)
		}
	}
}

func isUnavailableRetweetOrigin(rp *rawPost) bool {
	if rp == nil {
		return true
	}
	if isWeiboDeletedFlag(rp.Deleted) {
		return true
	}
	if rp.User == nil || rp.User.uidString() == "" {
		return true
	}
	rawText := rawPostPlainText(rp)
	if !rawPostHasMediaOrRetweet(rp) && !parseJSONBoolOrInt(rp.IsLongText) && isStandaloneWeiboUnavailablePrompt(rawText) {
		return true
	}
	return false
}

func isWeiboDeletedFlag(raw json.RawMessage) bool {
	del := strings.TrimSpace(rawNumberOrString(raw))
	return del == "1" || strings.EqualFold(del, "true")
}

func rawPostPlainText(rp *rawPost) string {
	if rp == nil {
		return ""
	}
	if t := strings.TrimSpace(rp.TextRaw); t != "" {
		return t
	}
	return stripHTMLText(rp.Text)
}

func hasRawJSONMediaPayload(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) ||
		bytes.Equal(trimmed, []byte("[]")) || bytes.Equal(trimmed, []byte("{}")) {
		return false
	}
	return true
}

func rawPostHasMediaOrRetweet(rp *rawPost) bool {
	if rp == nil {
		return false
	}
	if len(rp.PicIDs) > 0 || len(rp.MixMediaIDs) > 0 ||
		(rp.MixMediaInfo != nil && len(rp.MixMediaInfo.Items) > 0) ||
		rp.PageInfo != nil || rp.RetweetedStatus != nil ||
		len(rp.PicInfos) > 0 || len(rp.LivePhoto) > 0 ||
		hasRawJSONMediaPayload(rp.Pics) || hasRawJSONMediaPayload(rp.PicURLs) ||
		strings.TrimSpace(rp.OriginalPic) != "" ||
		strings.TrimSpace(rp.BMiddlePic) != "" ||
		strings.TrimSpace(rp.ThumbnailPic) != "" {
		return true
	}
	return false
}

const maxWeiboStandalonePromptRunes = 64

// weiboStandaloneDeletedPrefixes are distinctive system-only prefix prompts
// (e.g. "抱歉，此微博已被作者删除。查看帮助：...") that Weibo emits verbatim.
var weiboStandaloneDeletedPrefixes = []string{
	"抱歉，此微博已被作者删除",
}

// weiboStandaloneDeletedExact are shorter deletion prompts that must match the
// entire prompt (ignoring trailing punctuation or Weibo's "查看帮助" suffix) when
// no structural tombstone flag (deleted:"1" or user==nil) is present.
var weiboStandaloneDeletedExact = []string{
	"此微博已被作者删除",
	"该微博已被作者删除",
	"该微博已被删除",
	"该微博不存在",
	"此微博不存在",
}

var weiboStandalonePrivateOrRestrictedPrefixes = []string{
	"抱歉，作者已设置仅展示",
	"作者已设置仅展示",
	"由于作者设置，你暂时没有这条微博的查看权限",
	"由于博主设置，你暂时没有这条微博的查看权限",
	"由于博主设置，目前内容暂不可见",
	"由于博主设置仅展示",
	"该微博因被多人举报",
}

var weiboStandalonePrivateOrRestrictedExact = []string{
	"目前内容暂不可见",
	"此微博已不可见",
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func matchesExactWeiboSystemPrompt(s string, exacts []string) bool {
	trimmed := strings.TrimRight(s, "。！!.，, ")
	for _, ex := range exacts {
		if trimmed == ex {
			return true
		}
		if strings.HasPrefix(s, ex) {
			rest := strings.TrimLeft(strings.TrimPrefix(s, ex), "。！!.，, ")
			if strings.HasPrefix(rest, "查看帮助") || strings.HasPrefix(rest, "此微博已不可见") {
				return true
			}
		}
	}
	return false
}

func isStandaloneWeiboDeletedPrompt(raw string) bool {
	clean := site.SanitizeTombstoneReason(raw)
	if clean == "" || utf8.RuneCountInString(clean) > maxWeiboStandalonePromptRunes {
		return false
	}
	return hasAnyPrefix(clean, weiboStandaloneDeletedPrefixes) ||
		matchesExactWeiboSystemPrompt(clean, weiboStandaloneDeletedExact)
}

func isStandaloneWeiboPrivateOrRestrictedPrompt(raw string) bool {
	clean := site.SanitizeTombstoneReason(raw)
	if clean == "" || utf8.RuneCountInString(clean) > maxWeiboStandalonePromptRunes {
		return false
	}
	return hasAnyPrefix(clean, weiboStandalonePrivateOrRestrictedPrefixes) ||
		matchesExactWeiboSystemPrompt(clean, weiboStandalonePrivateOrRestrictedExact)
}

func isStandaloneWeiboUnavailablePrompt(raw string) bool {
	return isStandaloneWeiboDeletedPrompt(raw) || isStandaloneWeiboPrivateOrRestrictedPrompt(raw)
}

func isWeiboDeletedPrompt(s string) bool {
	return containsAny(s,
		"抱歉，此微博已被作者删除",
		"此微博已被作者删除",
		"该微博已被作者删除",
		"该微博已被删除",
		"该微博不存在",
		"此微博不存在",
	)
}

func isWeiboPrivateOrRestrictedPrompt(s string) bool {
	return containsAny(s,
		"抱歉，作者已设置仅展示",
		"作者已设置仅展示",
		"由于作者设置，你暂时没有这条微博的查看权限",
		"由于博主设置",
		"没有这条微博的查看权限",
		"目前内容暂不可见",
		"此微博已不可见",
		"内容暂不可见",
		"该微博因被多人举报",
		"暂不可查看",
	)
}

func isWeiboPermissionPrompt(s string) bool {
	return containsAny(s,
		"作者已设置",
		"博主设置",
		"查看权限",
	)
}

// classifyWeiboUnavailable inspects a rawPost for explicit Weibo deletion,
// half-year visibility restriction, permission denial, or unavailable tombstones
// (used for both retweet origins and top-level all_fav entries).
func classifyWeiboUnavailable(rp *rawPost) (kind site.AccountTombstoneKind, unavailableKind string, reason string, ok bool) {
	if rp == nil {
		return site.AccountTombstonePrivateOrUnavailable, site.ErrKindUnavailable, "原微博已删除或暂不可见", true
	}
	deletedFlag := isWeiboDeletedFlag(rp.Deleted)
	rawText := rawPostPlainText(rp)
	hasMediaOrRetweet := rawPostHasMediaOrRetweet(rp)
	noUser := rp.User == nil || rp.User.uidString() == ""

	// Path 1: Explicit structural tombstone signal (deleted:"1" or user==nil without media/retweet).
	if deletedFlag || (noUser && !hasMediaOrRetweet) {
		// Check explicit private/half-year-hidden/restricted prompts before deletedFlag
		// because Weibo occasionally pairs deleted:"1" with visibility-restricted prompts.
		if isWeiboPrivateOrRestrictedPrompt(rawText) {
			uKind := site.ErrKindUnavailable
			if isWeiboPermissionPrompt(rawText) {
				uKind = site.ErrKindForbidden
			}
			return site.AccountTombstonePrivateOrUnavailable, uKind, firstNonEmpty(rawText, "该微博当前不可见"), true
		}
		if deletedFlag || isWeiboDeletedPrompt(rawText) {
			return site.AccountTombstoneDeleted, site.ErrKindUnavailable, firstNonEmpty(rawText, "该微博已被作者删除"), true
		}
		return site.AccountTombstonePrivateOrUnavailable, site.ErrKindUnavailable, firstNonEmpty(rawText, "原微博已删除或暂不可见"), true
	}

	// Path 2: No structural tombstone signal (valid user, no deleted flag).
	// Require an anchored standalone short system prompt (no media/retweet, not long text,
	// <= 64 runes) so normal plain-text favorites mentioning deletion/visibility phrases
	// are never misclassified as tombstones.
	if hasMediaOrRetweet || parseJSONBoolOrInt(rp.IsLongText) {
		return "", "", "", false
	}
	if isStandaloneWeiboPrivateOrRestrictedPrompt(rawText) {
		uKind := site.ErrKindUnavailable
		if isWeiboPermissionPrompt(rawText) {
			uKind = site.ErrKindForbidden
		}
		return site.AccountTombstonePrivateOrUnavailable, uKind, firstNonEmpty(rawText, "该微博当前不可见"), true
	}
	if isStandaloneWeiboDeletedPrompt(rawText) {
		return site.AccountTombstoneDeleted, site.ErrKindUnavailable, firstNonEmpty(rawText, "该微博已被作者删除"), true
	}
	return "", "", "", false
}

func extractUnavailableRetweetReason(rp *rawPost) string {
	if rp != nil {
		if t := strings.TrimSpace(rp.TextRaw); t != "" {
			return t
		}
		if t := stripHTMLText(rp.Text); t != "" {
			return t
		}
	}
	return "原微博已删除或暂不可见"
}

func parseVisibility(raw *struct {
	Type   json.RawMessage `json:"type"`
	ListID json.RawMessage `json:"list_id"`
}) VisibilityInfo {
	if raw == nil {
		return VisibilityInfo{Type: 0, Label: "公开"}
	}
	vType := parseJSONInt(raw.Type)
	listID := strings.TrimSpace(rawNumberOrString(raw.ListID))
	if listID == "0" {
		listID = ""
	}
	switch vType {
	case 0:
		return VisibilityInfo{Type: 0, ListID: listID, Label: "公开"}
	case 1:
		return VisibilityInfo{Type: 1, ListID: listID, Label: "仅自己可见"}
	default:
		return VisibilityInfo{Type: vType, ListID: listID, Label: "受限可见（粉丝/好友圈/分组）"}
	}
}

func (c *Client) parsePostMediaItems(rp *rawPost, opt PostOptions) []ImageAsset {
	items, _ := c.parsePostMediaItemsWithMeta(rp, opt)
	return items
}

func (c *Client) parsePostMediaItemsWithMeta(rp *rawPost, opt PostOptions) ([]ImageAsset, bool) {
	if rp == nil {
		return nil, false
	}
	// Priority 1: mix_media_info.items[] preserves exact author ordering of mixed pics + videos (weibo.md §4.4 #2).
	if rp.MixMediaInfo != nil && len(rp.MixMediaInfo.Items) > 0 {
		out := make([]ImageAsset, 0, len(rp.MixMediaInfo.Items))
		incomplete := false
		for _, item := range rp.MixMediaInfo.Items {
			itemType := strings.ToLower(strings.TrimSpace(item.Type))
			switch itemType {
			case "pic", "livephoto", "livephotos":
				var pi struct {
					rawPicInfo
					VideoSrc string `json:"video_src"`
				}
				dec := json.NewDecoder(bytes.NewReader(item.Data))
				dec.UseNumber()
				if err := dec.Decode(&pi); err != nil {
					continue
				}
				if pi.Video == "" && strings.TrimSpace(pi.VideoSrc) != "" {
					pi.Video = strings.TrimSpace(pi.VideoSrc)
				}
				if (itemType == "livephoto" || itemType == "livephotos") && strings.TrimSpace(pi.Type) == "" {
					pi.Type = "livephoto"
				}
				picID := strings.TrimSpace(pi.PicID)
				if picID == "" {
					picID = strings.TrimSpace(item.ID)
				}
				if asset, ok := c.buildImageAsset(len(out)+1, picID, &pi.rawPicInfo, opt.ImageURLRewriter); ok {
					out = append(out, asset)
				}

			case "video":
				var mv struct {
					ObjectID  string            `json:"object_id"`
					PagePic   json.RawMessage   `json:"page_pic"`
					URLs      map[string]string `json:"urls"`
					MediaInfo *rawMediaInfo     `json:"media_info"`
				}
				dec := json.NewDecoder(bytes.NewReader(item.Data))
				dec.UseNumber()
				if err := dec.Decode(&mv); err != nil {
					continue
				}
				selRes := c.selectVideoStreamsWithDetails(mv.MediaInfo, mv.URLs, opt.StreamOptions)
				streams := selRes.streams
				coverURL := extractPagePicURL(mv.PagePic, mv.MediaInfo, c.allowLocalhost)
				oid := strings.TrimSpace(mv.ObjectID)
				if oid == "" {
					oid = strings.TrimSpace(item.ID)
				}
				if len(streams) == 0 {
					if coverURL == "" && oid == "" && !selRes.skippedHLS {
						continue
					}
					durSec := 0
					if mv.MediaInfo != nil {
						durSec = int(parseJSONFloat64(mv.MediaInfo.Duration) + 0.5)
					}
					if !selRes.skippedHLS {
						incomplete = true
					}
					out = append(out, ImageAsset{
						Index:            len(out) + 1,
						ObjectID:         oid,
						Kind:             MediaKindVideo,
						DurationSec:      durSec,
						PublicPreviewURL: SafePublicImageURL(coverURL),
						URL:              coverURL,
						HLSOnly:          selRes.skippedHLS,
						HLSURLs:          append([]string(nil), selRes.hlsURLs...),
					})
					continue
				}
				sel := streams[0]
				durSec := sel.DurationSec
				if durSec == 0 && mv.MediaInfo != nil {
					durSec = int(parseJSONFloat64(mv.MediaInfo.Duration) + 0.5)
				}
				out = append(out, ImageAsset{
					Index:              len(out) + 1,
					ObjectID:           oid,
					Kind:               MediaKindVideo,
					Width:              sel.Width,
					Height:             sel.Height,
					DurationSec:        durSec,
					PublicPreviewURL:   SafePublicImageURL(coverURL),
					URL:                coverURL,
					MotionURL:          sel.URL,
					MotionFallbackURLs: append([]string(nil), sel.FallbackURLs...),
					LegacyFallback:     selRes.legacy,
					VideoStream:        &sel,
				})
			}
		}
		if len(out) > 0 {
			return out, incomplete
		}
	}

	// Priority 2: pic_ids[] slice order indexing pic_infos[id] (supports >9 / 10..18+ images, never iterates map!).
	if len(rp.PicIDs) > 0 && len(rp.PicInfos) > 0 {
		out := make([]ImageAsset, 0, len(rp.PicIDs))
		var fallbackByID map[string]ImageAsset
		incomplete := false
		for _, picID := range rp.PicIDs {
			picID = strings.TrimSpace(picID)
			if picID == "" {
				continue
			}
			if pi := rp.PicInfos[picID]; pi != nil {
				if asset, ok := c.buildImageAsset(len(out)+1, picID, pi, opt.ImageURLRewriter); ok {
					out = append(out, asset)
					continue
				}
			}
			if fallbackByID == nil {
				fallbackByID = make(map[string]ImageAsset, len(rp.PicIDs))
				for _, fb := range c.buildMobilePicAssets(rp, opt.ImageURLRewriter) {
					if fb.PicID != "" {
						fallbackByID[fb.PicID] = fb
					}
				}
				for _, fb := range c.buildPicIDFallbackAssets(rp, opt.ImageURLRewriter) {
					if fb.PicID != "" {
						if _, exists := fallbackByID[fb.PicID]; !exists {
							fallbackByID[fb.PicID] = fb
						}
					}
				}
			}
			if fb, ok := fallbackByID[picID]; ok {
				fb.Index = len(out) + 1
				out = append(out, fb)
				incomplete = true
			}
		}
		if len(out) > 0 {
			return out, incomplete
		}
	}

	// Priority 3: mobile/favorites pics[] array or numeric-keyed object (preserves slice/index order).
	if mobileAssets := c.buildMobilePicAssets(rp, opt.ImageURLRewriter); len(mobileAssets) > 0 {
		return mobileAssets, false
	}

	// Priority 4: pic_infos map without pic_ids (sorted deterministically by key).
	if len(rp.PicInfos) > 0 {
		keys := make([]string, 0, len(rp.PicInfos))
		for k := range rp.PicInfos {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]ImageAsset, 0, len(keys))
		for _, k := range keys {
			pi := rp.PicInfos[k]
			if pi == nil {
				continue
			}
			if asset, ok := c.buildImageAsset(len(out)+1, strings.TrimSpace(k), pi, opt.ImageURLRewriter); ok {
				out = append(out, asset)
			}
		}
		if len(out) > 0 {
			return out, false
		}
	}

	// Priority 5: abbreviated pic_ids / pic_urls / original_pic / bmiddle_pic / thumbnail_pic without pic_infos
	// (common in ajax/favorites/all_fav and abbreviated retweeted_status). Mark incomplete=true so GetPost and
	// download planning still upgrade LivePhotos / largest original tiers when statuses/show has pic_infos.
	if fallbackAssets := c.buildPicIDFallbackAssets(rp, opt.ImageURLRewriter); len(fallbackAssets) > 0 {
		return fallbackAssets, true
	}

	return nil, false
}

func (c *Client) buildImageAsset(index int, picID string, pi *rawPicInfo, rewriter func(picID, rawURL string) (string, bool)) (ImageAsset, bool) {
	if pi == nil {
		return ImageAsset{}, false
	}
	if picID == "" {
		picID = strings.TrimSpace(pi.PicID)
	}

	// Size priority per weibo.md §4.4 #3 & §13.1 #10: largest > original > mw2000 > large > woriginal > bmiddle (then thumbnail).
	type tierCand struct {
		priority int
		url      string
		width    int
		height   int
		area     int64
		tierRank int
		fullRes  bool
	}
	orderedVariants := []*rawPicVariant{
		pi.Largest,
		pi.Original,
		pi.MW2000,
		pi.Large,
		pi.WOriginal,
		pi.BMiddle,
		pi.Thumbnail,
	}
	cands := make([]tierCand, 0, len(orderedVariants))
	seenURL := make(map[string]bool)
	for i, v := range orderedVariants {
		if v == nil {
			continue
		}
		u := normalizeWeiboMediaURL(v.URL, c.allowLocalhost)
		if u == "" || seenURL[u] {
			continue
		}
		seenURL[u] = true
		w := parseJSONInt(v.Width)
		h := parseJSONInt(v.Height)
		cands = append(cands, tierCand{
			priority: i,
			url:      u,
			width:    w,
			height:   h,
			area:     int64(w) * int64(h),
			tierRank: sinaimgURLTierRank(u),
			fullRes:  isFullResolutionTier(orderedVariants, i, pi),
		})
	}
	if len(cands) == 0 {
		return ImageAsset{}, false
	}

	picType := strings.ToLower(strings.TrimSpace(pi.Type))
	// Verify largest pixel area among populated tiers while preserving priority order on ties.
	// A dim-less compressed/resized candidate (e.g. /orj960/ original with area==0) must NOT
	// block promotion to a populated higher-tier candidate (mw2000/large/woriginal), whereas a
	// dim-less /large/ original must NOT be downgraded to a smaller populated /orj960/ tier.
	bestIdx := 0
	for i := 1; i < len(cands); i++ {
		cur := cands[bestIdx]
		cand := cands[i]
		if picType == "gif" {
			curIsGIF := isGIFImageURL(cur.url)
			candIsGIF := isGIFImageURL(cand.url)
			if !curIsGIF && candIsGIF && cand.fullRes {
				bestIdx = i
				continue
			}
			if curIsGIF && !candIsGIF {
				continue
			}
		}
		switch {
		case cur.area > 0 && cand.area > 0:
			if cand.area > cur.area {
				bestIdx = i
			}
		case cur.area == 0 && cand.area > 0:
			if cand.fullRes && (cand.tierRank >= cur.tierRank || !cur.fullRes) {
				bestIdx = i
			}
		case cur.area == 0 && cand.area == 0:
			if cand.fullRes && (!cur.fullRes || cand.tierRank > cur.tierRank) {
				bestIdx = i
			}
		}
	}
	primary := cands[bestIdx]
	isGIF := picType == "gif" || isGIFImageURL(primary.url)
	// Fallbacks are full-resolution tiers only. bmiddle and the thumbnail are
	// recompressed previews; saving one when the original fails would pass a
	// lower-quality picture off as the original (user request 2026-11-24).
	// A tier with known dimensions smaller than the primary, a resized /orj960/
	// or /orj1080/ URL when primary is larger/higher-tier, or a non-.gif URL on
	// a GIF slot is excluded too.
	fallbacks := make([]string, 0, len(cands)-1)
	for i, cand := range cands {
		if i == bestIdx || !cand.fullRes {
			continue
		}
		if isGIF && !isGIFImageURL(cand.url) {
			continue
		}
		if primary.area > 0 && cand.area > 0 && cand.area < primary.area {
			continue
		}
		if isResizedOrjSinaimgURL(cand.url) {
			if primary.tierRank > cand.tierRank && (cand.area == 0 || primary.area == 0 || cand.area < primary.area) {
				continue
			}
			if isOrj960SinaimgURL(cand.url) && primary.width > 960 && (cand.area == 0 || cand.area < primary.area) {
				continue
			}
			if isOrj1080SinaimgURL(cand.url) && primary.width > 1080 && (cand.area == 0 || cand.area < primary.area) {
				continue
			}
		}
		fallbacks = append(fallbacks, cand.url)
	}

	kind := MediaKindImage
	var motionURL string
	var gifVideoURL string
	var needsLivePhotoHop bool

	switch {
	case isGIF:
		kind = MediaKindGIF
		if v := normalizeWeiboMediaURL(pi.Video, c.allowLocalhost); v != "" {
			gifVideoURL = v
		}
	case picType == "livephoto" || picType == "livephotos":
		kind = MediaKindLivePhoto
		motionURL = normalizeWeiboMediaURL(pi.Video, c.allowLocalhost)
		if motionURL != "" && site.IsWeiboLivePhotoInitialURL(motionURL) {
			needsLivePhotoHop = true
		}
	}

	// Keep URL strictly at the official highest-resolution original (largest/original/mw2000/large).
	// When watermark-free dual-save is enabled, populate WatermarkFreeURL with the /oslarge/
	// companion address (690px-wide maximum watermark-free tier per ACT-023 V-07 & DEC-078).
	// Animated GIFs never generate a companion URL.
	var watermarkFreeURL string
	if kind != MediaKindGIF && rewriter != nil {
		if rewritten, ok := rewriter(picID, primary.url); ok && rewritten != "" && rewritten != primary.url {
			watermarkFreeURL = rewritten
		}
	}

	return ImageAsset{
		Index:             index,
		PicID:             picID,
		Kind:              kind,
		Width:             primary.width,
		Height:            primary.height,
		PublicPreviewURL:  SafePublicImageURL(primary.url),
		URL:               primary.url,
		FallbackURLs:      fallbacks,
		WatermarkFreeURL:  watermarkFreeURL,
		MotionURL:         motionURL,
		GIFVideoURL:       gifVideoURL,
		NeedsLivePhotoHop: needsLivePhotoHop,
	}, true
}

func isGIFImageURL(rawURL string) bool {
	return site.IsWeiboGIFImageURL(rawURL)
}

func isRewritableSinaimgPhotoHost(host string) bool {
	return site.IsRewritableWeiboSinaimgPhotoHost(host)
}

func hasQueryOrSignedMarker(rawURL string, u *url.URL) bool {
	return site.HasWeiboQueryOrSignedMarker(rawURL, u)
}

// isOSLargeSinaimgURL reports whether rawURL points at a sinaimg.cn /oslarge/ path.
func isOSLargeSinaimgURL(rawURL string) bool {
	return site.IsWeiboOSLargeSinaimgURL(rawURL)
}

// RewriteWatermarkFreeImageURL rewrites a public, unsigned static Weibo photo CDN URL
// (explicitly allowlisted wx/ww/ws/wt[1-4].sinaimg.cn) to the /oslarge/ companion path
// segment (690px-wide watermark-free maximum tier observed in ACT-023 V-07; saved alongside
// the official original per DEC-078). Animated .gif URLs, query-signed/parameterized URLs,
// and all non-photo sinaimg.cn hosts (e.g. Sina Blog s1..s16, portal n/k/p/r*, zzx,
// *.us, avatar hosts) are left untouched.
func RewriteWatermarkFreeImageURL(rawURL string) (string, bool) {
	return site.RewriteWeiboWatermarkFreeImageURL(rawURL)
}

func fallbackFromOSLargeURL(rawURL string) (string, bool) {
	return site.FallbackWeiboOSLargeToLargeURL(rawURL)
}

// RewriteSinaimgPath rewrites a public, unsigned Weibo photo CDN size segment
// (e.g. /mw2000/, /large/, /orj960/) to targetSize (such as "oslarge") ONLY on
// explicitly allowlisted Weibo photo hosts (wx/ww/ws/wt[1-4].sinaimg.cn).
// Query-signed/parameterized URLs and all non-photo sinaimg.cn hosts (Sina Blog
// s1..s16.sinaimg.cn, portal n/k/p/r*.sinaimg.cn, zzx.sinaimg.cn, *.us.sinaimg.cn,
// avatar hosts) are never rewritten because path mutation breaks HMAC signatures or
// returns HTTP 403 / non-media errors.
func RewriteSinaimgPath(rawURL, targetSize string) (string, bool) {
	return site.RewriteWeiboSinaimgPath(rawURL, targetSize)
}

func (c *Client) parsePageInfo(pi *rawPageInfo, opts StreamSelectOptions) (*VideoAsset, *RichCard) {
	if pi == nil {
		return nil, nil
	}
	objType := strings.ToLower(strings.TrimSpace(pi.ObjectType))
	pageType := strings.ToLower(strings.TrimSpace(rawNumberOrString(pi.Type)))
	pageURL := strings.TrimSpace(pi.PageURL)
	resolvedCardURL := NormalizeWeiboJumpURL(pageURL, c.allowLocalhost)
	lowerURL := strings.ToLower(pageURL)
	lowerResolvedURL := strings.ToLower(resolvedCardURL)
	rawTitle := strings.TrimSpace(pi.PageTitle)
	title := rawTitle
	desc := strings.TrimSpace(pi.PageDesc)
	c1 := strings.TrimSpace(pi.Content1)
	c2 := strings.TrimSpace(pi.Content2)
	if title == "" && c1 != "" {
		title = c1
		if desc == "" && c2 != "" && c2 != title {
			desc = c2
		}
	} else if desc == "" {
		if c1 != "" && c1 != title {
			desc = c1
		} else if c2 != "" && c2 != title {
			desc = c2
		}
	}

	// 1. Live card MUST NEVER be treated as a downloadable MP4 (weibo.md §4.5 #1, §4.6).
	if objType == "live" || pageType == "live" || (pi.MediaInfo != nil && parseJSONInt64(pi.MediaInfo.LiveStatus) == 1) {
		cover := extractPageInfoCoverURL(pi, c.allowLocalhost)
		return nil, &RichCard{
			Kind:            CardKindLive,
			Label:           "直播（暂不支持录制）",
			Title:           title,
			Desc:            desc,
			URL:             resolvedCardURL,
			CoverURL:        SafePublicImageURL(cover),
			RuntimeCoverURL: cover,
			ObjectID:        strings.TrimSpace(pi.ObjectID),
			Unsupported:     true,
		}
	}

	// 2. Movie entry card (type == "5" or object_type == "movie") has no downloadable video stream (§4.5 #1).
	if pageType == "5" || objType == "movie" {
		return nil, &RichCard{
			Kind:        CardKindWebpage,
			Label:       "影视词条",
			Title:       title,
			Desc:        desc,
			URL:         resolvedCardURL,
			Unsupported: true,
		}
	}

	// 3. Article card (§4.6).
	if objType == "article" || pageType == "article" || pageType == "24" ||
		strings.Contains(lowerURL, "card.weibo.com/article/") || strings.Contains(lowerURL, "/ttarticle/") ||
		strings.Contains(lowerResolvedURL, "card.weibo.com/article/") || strings.Contains(lowerResolvedURL, "/ttarticle/") {
		cover := extractPageInfoCoverURL(pi, c.allowLocalhost)
		return nil, &RichCard{
			Kind:            CardKindArticle,
			Label:           "头条文章",
			Title:           title,
			Desc:            desc,
			URL:             resolvedCardURL,
			CoverURL:        SafePublicImageURL(cover),
			RuntimeCoverURL: cover,
			ObjectID:        strings.TrimSpace(pi.ObjectID),
			Unsupported:     true,
		}
	}

	// 4. Vote card (§4.6).
	if objType == "vote" || pageType == "vote" || strings.Contains(lowerURL, "vote.weibo.com") || strings.Contains(lowerResolvedURL, "vote.weibo.com") {
		return nil, &RichCard{
			Kind:        CardKindVote,
			Label:       "投票（暂不支持）",
			Title:       title,
			Desc:        desc,
			URL:         resolvedCardURL,
			ObjectID:    strings.TrimSpace(pi.ObjectID),
			Unsupported: true,
		}
	}

	// 5. Music / audio card (§4.6).
	if objType == "audio" || objType == "music" || pageType == "music" || pageType == "audio" {
		cover := extractPageInfoCoverURL(pi, c.allowLocalhost)
		return nil, &RichCard{
			Kind:            CardKindMusic,
			Label:           "音乐",
			Title:           title,
			Desc:            desc,
			URL:             resolvedCardURL,
			CoverURL:        SafePublicImageURL(cover),
			RuntimeCoverURL: cover,
			ObjectID:        strings.TrimSpace(pi.ObjectID),
			Unsupported:     true,
		}
	}

	// 6. Downloadable VOD video (object_type == "video" or type == "11"/"video" or 1034: oid).
	if rawPageInfoLooksLikeVideo(pi) {
		selRes := c.selectVideoStreamsWithDetails(pi.MediaInfo, pi.URLs, opts)
		streams, legacy, skippedOffAllowlist, skippedHLS := selRes.streams, selRes.legacy, selRes.skippedOffAllowlist, selRes.skippedHLS
		cover := extractPageInfoCoverURL(pi, c.allowLocalhost)
		vidTitle := rawTitle
		if vidTitle == "" && pi.MediaInfo != nil {
			vidTitle = strings.TrimSpace(pi.MediaInfo.VideoTitle)
		}
		if vidTitle == "" && pi.MediaInfo != nil {
			vidTitle = strings.TrimSpace(pi.MediaInfo.Name)
		}
		if vidTitle == "" {
			vidTitle = title
		}
		durSec := 0
		if pi.MediaInfo != nil {
			durSec = int(parseJSONFloat64(pi.MediaInfo.Duration) + 0.5)
		}
		if len(streams) > 0 {
			sel := streams[0]
			if sel.DurationSec > 0 {
				durSec = sel.DurationSec
			}
			allAudioOnly := true
			for _, st := range streams {
				if !st.AudioOnly {
					allAudioOnly = false
					break
				}
			}
			return &VideoAsset{
				ObjectID:       strings.TrimSpace(pi.ObjectID),
				Title:          vidTitle,
				DurationSec:    durSec,
				PublicCoverURL: SafePublicImageURL(cover),
				CoverURL:       cover,
				Selected:       &sel,
				Streams:        streams,
				AudioOnly:      allAudioOnly,
				LegacyFallback: legacy,
			}, nil
		}
		if skippedHLS {
			return &VideoAsset{
				ObjectID:       strings.TrimSpace(pi.ObjectID),
				Title:          vidTitle,
				DurationSec:    durSec,
				PublicCoverURL: SafePublicImageURL(cover),
				CoverURL:       cover,
				HLSOnly:        true,
				HLSURLs:        append([]string(nil), selRes.hlsURLs...),
			}, nil
		}
		// Legacy external video embeds (e.g. non-1034: Sina Video / Miaopai posts whose only
		// stream URLs point at off-allowlist legacy hosts) have zero allowlisted Weibo CDN streams.
		// Degrade them cleanly to an external link card with any allowlisted cover instead of
		// emitting a blocked download failure or fabricating video completion.
		if skippedOffAllowlist && !reVideoOID.MatchString(strings.TrimSpace(pi.ObjectID)) {
			cardURL := resolvedCardURL
			if cardURL == "" && pi.MediaInfo != nil {
				cardURL = NormalizeWeiboJumpURL(pi.MediaInfo.H5URL, c.allowLocalhost)
			}
			return nil, &RichCard{
				Kind:            CardKindWebpage,
				Label:           "外部视频链接",
				Title:           vidTitle,
				Desc:            desc,
				URL:             cardURL,
				CoverURL:        SafePublicImageURL(cover),
				RuntimeCoverURL: cover,
				ObjectID:        strings.TrimSpace(pi.ObjectID),
				Unsupported:     true,
			}
		}
		// Abbreviated video page_info (common in all_fav and embedded retweeted_status) omits inline
		// stream URLs: preserve cover, title, duration, and object_id as an incomplete VideoAsset so
		// list views render the video cover card instead of misclassifying it as a webpage link.
		if pi.MediaInfo == nil || len(pi.MediaInfo.PlaybackList) == 0 {
			return &VideoAsset{
				ObjectID:       strings.TrimSpace(pi.ObjectID),
				Title:          vidTitle,
				DurationSec:    durSec,
				PublicCoverURL: SafePublicImageURL(cover),
				CoverURL:       cover,
			}, nil
		}
	}

	// 7. Generic webpage / user profile / topic / place / search / story / collection card (§4.6).
	// NEVER reuse topic/search/place page_pic as post cover!
	if objType != "" || title != "" || desc != "" || pageURL != "" {
		rawCover := ""
		if objType == "topic" || objType == "search" || objType == "place" ||
			pageType == "topic" || pageType == "search" || pageType == "place" {
			rawCover = ""
		} else {
			rawCover = extractPageInfoCoverURL(pi, c.allowLocalhost)
		}
		label := "网页链接"
		switch objType {
		case "topic":
			label = "超话/话题"
		case "place":
			label = "地点"
		case "collection":
			label = "视频合集"
		case "user":
			label = "微博主页"
		default:
			if isWeiboUserProfileURL(resolvedCardURL) {
				label = "微博主页"
			}
		}
		return nil, &RichCard{
			Kind:            CardKindWebpage,
			Label:           label,
			Title:           title,
			Desc:            desc,
			URL:             resolvedCardURL,
			CoverURL:        SafePublicImageURL(rawCover),
			RuntimeCoverURL: rawCover,
			ObjectID:        strings.TrimSpace(pi.ObjectID),
			Unsupported:     true,
		}
	}

	return nil, nil
}

func isWeiboUserProfileURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host != "weibo.com" && host != "www.weibo.com" && host != "m.weibo.cn" && host != "weibo.cn" {
		return false
	}
	segs := site.SplitCleanPath(u.Path)
	if len(segs) == 2 && (strings.EqualFold(segs[0], "u") || strings.EqualFold(segs[0], "n")) && strings.TrimSpace(segs[1]) != "" {
		return true
	}
	return false
}

// isNonProgressiveVideoURL reports whether rawURL points to a segmented/live-replay
// stream (HLS .m3u8/.m3u or FLV) that cannot be downloaded and validated as a single-file MP4.
func isNonProgressiveVideoURL(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	if u, err := url.Parse(trimmed); err == nil {
		lp := strings.ToLower(strings.TrimSpace(u.Path))
		if strings.HasSuffix(lp, ".m3u8") || strings.HasSuffix(lp, ".m3u") || strings.HasSuffix(lp, ".flv") || strings.Contains(lp, ".m3u8") {
			return true
		}
		q := u.Query()
		for _, key := range []string{"format", "protocol", "ext", "stream_type", "play_type"} {
			for _, val := range q[key] {
				switch strings.ToLower(strings.TrimSpace(val)) {
				case "m3u8", "m3u", "hls", "flv":
					return true
				}
			}
		}
		if strings.Contains(strings.ToLower(u.RawQuery), ".m3u8") {
			return true
		}
	}
	lower := strings.ToLower(trimmed)
	return strings.Contains(lower, ".m3u8") || strings.HasSuffix(lower, ".m3u") || strings.HasSuffix(lower, ".flv")
}

func isNonProgressiveVideoMimeOrProtocol(mime, proto string) bool {
	switch strings.ToLower(strings.TrimSpace(mime)) {
	case "application/vnd.apple.mpegurl", "application/x-mpegurl", "audio/mpegurl", "audio/x-mpegurl", "video/x-flv", "video/mp2t":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case "hls", "m3u8", "flv", "rtmp":
		return true
	}
	return false
}

// isDownloadableHLSURL reports whether rawURL/mime/proto represents an HLS
// playlist (.m3u8/.m3u or HLS MIME/protocol, including Weibo's video/mp2t + .m3u8
// live replays) suitable for pure-Go HLS VOD download, excluding FLV/RTMP streams.
func isDownloadableHLSURL(rawURL, mime, proto string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	m := strings.ToLower(strings.TrimSpace(mime))
	p := strings.ToLower(strings.TrimSpace(proto))
	if m == "video/x-flv" || p == "flv" || p == "rtmp" {
		return false
	}
	if u, err := url.Parse(trimmed); err == nil {
		lp := strings.ToLower(strings.TrimSpace(u.Path))
		if strings.HasSuffix(lp, ".flv") {
			return false
		}
		q := u.Query()
		for _, key := range []string{"format", "protocol", "ext", "stream_type", "play_type"} {
			for _, val := range q[key] {
				if strings.EqualFold(strings.TrimSpace(val), "flv") {
					return false
				}
			}
		}
		if strings.HasSuffix(lp, ".m3u8") || strings.HasSuffix(lp, ".m3u") || strings.Contains(lp, ".m3u8") {
			return true
		}
		for _, key := range []string{"format", "protocol", "ext", "stream_type", "play_type"} {
			for _, val := range q[key] {
				switch strings.ToLower(strings.TrimSpace(val)) {
				case "m3u8", "m3u", "hls":
					return true
				}
			}
		}
		if strings.Contains(strings.ToLower(u.RawQuery), ".m3u8") {
			return true
		}
	}
	lower := strings.ToLower(trimmed)
	if strings.HasSuffix(lower, ".flv") {
		return false
	}
	if strings.Contains(lower, ".m3u8") || strings.HasSuffix(lower, ".m3u") {
		return true
	}
	switch m {
	case "application/vnd.apple.mpegurl", "application/x-mpegurl", "audio/mpegurl", "audio/x-mpegurl":
		return true
	}
	return p == "hls" || p == "m3u8"
}

type videoStreamSelection struct {
	streams             []VideoStream
	legacy              bool
	skippedOffAllowlist bool
	skippedHLS          bool
	hlsURLs             []string
}

type hlsCandidate struct {
	url      string
	priority int // higher wins (e.g. playback_list > replay_hd > legacy fields > component urls)
	tier     int
	pixels   int
	bitrate  int64
	order    int
}

func rankHLSCandidates(cands []hlsCandidate) []string {
	if len(cands) == 0 {
		return nil
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].priority != cands[j].priority {
			return cands[i].priority > cands[j].priority
		}
		if cands[i].tier != cands[j].tier {
			return cands[i].tier > cands[j].tier
		}
		if cands[i].pixels != cands[j].pixels {
			return cands[i].pixels > cands[j].pixels
		}
		if cands[i].bitrate != cands[j].bitrate {
			return cands[i].bitrate > cands[j].bitrate
		}
		return cands[i].order < cands[j].order
	})
	seen := make(map[string]bool, len(cands))
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		if c.url == "" || seen[c.url] {
			continue
		}
		seen[c.url] = true
		out = append(out, c.url)
	}
	return out
}

func (c *Client) selectVideoStreams(mi *rawMediaInfo, opts StreamSelectOptions) ([]VideoStream, bool) {
	return c.selectVideoStreamsWithExtras(mi, nil, opts)
}

func (c *Client) selectVideoStreamsWithExtras(mi *rawMediaInfo, pageURLs map[string]string, opts StreamSelectOptions) ([]VideoStream, bool) {
	streams, legacy, _ := c.selectVideoStreamsWithStatus(mi, pageURLs, opts)
	return streams, legacy
}

func (c *Client) selectVideoStreamsWithStatus(mi *rawMediaInfo, pageURLs map[string]string, opts StreamSelectOptions) ([]VideoStream, bool, bool) {
	res := c.selectVideoStreamsWithDetails(mi, pageURLs, opts)
	return res.streams, res.legacy, res.skippedOffAllowlist
}

func (c *Client) selectVideoStreamsWithDetails(mi *rawMediaInfo, pageURLs map[string]string, opts StreamSelectOptions) videoStreamSelection {
	codecOrder := normalizeWeiboCodecOrder(opts)
	transport := c.MediaTransport()
	skippedOffAllowlist := false
	skippedHLS := false
	var hlsCands []hlsCandidate
	addHLSCand := func(u, mime, proto string, priority, tier, pixels int, bitrate int64) {
		if u == "" || transport.ValidateURL(u) != nil {
			return
		}
		if !isDownloadableHLSURL(u, mime, proto) {
			return
		}
		hlsCands = append(hlsCands, hlsCandidate{
			url:      u,
			priority: priority,
			tier:     tier,
			pixels:   pixels,
			bitrate:  bitrate,
			order:    len(hlsCands),
		})
	}
	isAllowedStreamURL := func(u string) bool {
		if u == "" {
			return false
		}
		if transport.ValidateURL(u) != nil {
			skippedOffAllowlist = true
			return false
		}
		if isNonProgressiveVideoURL(u) {
			skippedHLS = true
			return false
		}
		return true
	}

	var mediaDurFloat float64
	mediaDur := 0
	if mi != nil {
		mediaDurFloat = parseJSONFloat64(mi.Duration)
		mediaDur = int(mediaDurFloat + 0.5)
	}

	seenURL := make(map[string]bool)
	if mi != nil && len(mi.PlaybackList) > 0 {
		streams := make([]VideoStream, 0, len(mi.PlaybackList))
		for _, entry := range mi.PlaybackList {
			if entry.PlayInfo == nil {
				continue
			}
			rawURL := normalizeWeiboMediaURL(entry.PlayInfo.URL, c.allowLocalhost)
			if rawURL == "" || seenURL[rawURL] {
				continue
			}
			// Strictly filter out hidden tiers, non-MP4 (like scrubber_hd JPEG sprites!), and non-progressive protocols.
			if entry.Meta != nil && parseJSONBoolOrInt(entry.Meta.IsHidden) {
				continue
			}
			label := ""
			qualityIdx := 0
			qualityLabel := ""
			qualityDesc := ""
			if entry.Meta != nil {
				label = strings.TrimSpace(entry.Meta.Label)
				qualityIdx = parseJSONInt(entry.Meta.QualityIndex)
				qualityLabel = strings.TrimSpace(entry.Meta.QualityLabel)
				qualityDesc = strings.TrimSpace(entry.Meta.QualityDesc)
			}
			if strings.Contains(strings.ToLower(label), "scrubber") {
				continue
			}
			mime := strings.ToLower(strings.TrimSpace(entry.PlayInfo.Mime))
			proto := strings.ToLower(strings.TrimSpace(entry.PlayInfo.Protocol))
			if isNonProgressiveVideoURL(rawURL) || isNonProgressiveVideoMimeOrProtocol(mime, proto) {
				if transport.ValidateURL(rawURL) != nil {
					skippedOffAllowlist = true
				} else {
					skippedHLS = true
					w := parseJSONInt(entry.PlayInfo.Width)
					h := parseJSONInt(entry.PlayInfo.Height)
					tier := normalizeResolutionTier(w, h, qualityIdx, label, qualityLabel)
					br := parseJSONInt64(entry.PlayInfo.Bitrate)
					addHLSCand(rawURL, mime, proto, 300, tier, w*h, br)
				}
				continue
			}
			if mime != "video/mp4" && mime != "audio/mp4" {
				continue
			}
			if proto != "" && proto != "general" && proto != "http" && proto != "https" {
				continue
			}
			if !isAllowedStreamURL(rawURL) {
				continue
			}

			w := parseJSONInt(entry.PlayInfo.Width)
			h := parseJSONInt(entry.PlayInfo.Height)
			fps := int(parseJSONFloat64(entry.PlayInfo.FPS) + 0.5)
			rawDurFloat := parseJSONFloat64(entry.PlayInfo.Duration)
			dur := int(rawDurFloat + 0.5)
			if dur == 0 {
				dur = mediaDur
			}
			effectiveDurFloat := rawDurFloat
			if effectiveDurFloat <= 0 {
				effectiveDurFloat = mediaDurFloat
			}
			vCodec := strings.TrimSpace(entry.PlayInfo.VideoCodec)
			aCodec := strings.TrimSpace(entry.PlayInfo.AudioCodec)
			audioOnly := isExplicitWeiboAudioOnlyStream(w, h, fps, vCodec, aCodec, mime)
			if !audioOnly && fps == 0 {
				fps = inferFPSFromLabel(label + " " + qualityLabel + " " + qualityDesc)
			}
			size := parseJSONInt64(entry.PlayInfo.Size)
			bitrate := normalizeWeiboBitrateToBps(parseJSONInt64(entry.PlayInfo.Bitrate), size, effectiveDurFloat, !audioOnly && (w > 0 || h > 0))

			var codec string
			var shortEdge int
			var dr string
			if audioOnly {
				codec = detectWeiboAudioCodec(aCodec)
				shortEdge = 0
				qualityLabel = "音频"
			} else {
				codec = detectWeiboVideoCodec(vCodec, label)
				shortEdge = normalizeResolutionTier(w, h, qualityIdx, label, qualityLabel)
				if qualityLabel == "" && shortEdge > 0 {
					qualityLabel = resolutionTierLabel(shortEdge)
				}
				if entry.PlayInfo.Extension != nil && entry.PlayInfo.Extension.TranscodeInfo != nil {
					dr = strings.TrimSpace(entry.PlayInfo.Extension.TranscodeInfo.OriginVideoDR)
				}
				if dr == "" {
					dr = detectWeiboDynamicRange(label + " " + qualityLabel + " " + qualityDesc)
				}
			}
			audioSampleRate := parseJSONInt(entry.PlayInfo.AudioSampleRate)
			audioChannels := parseJSONInt(entry.PlayInfo.AudioChannels)

			seenURL[rawURL] = true
			streams = append(streams, VideoStream{
				Label:           label,
				QualityIndex:    qualityIdx,
				QualityLabel:    qualityLabel,
				QualityDesc:     qualityDesc,
				ShortEdge:       shortEdge,
				Width:           w,
				Height:          h,
				FPS:             fps,
				Bitrate:         bitrate,
				Size:            size,
				DurationSec:     dur,
				Codec:           codec,
				VideoCodec:      vCodec,
				AudioCodec:      aCodec,
				AudioSampleRate: audioSampleRate,
				AudioChannels:   audioChannels,
				DynamicRange:    dr,
				AudioOnly:       audioOnly,
				URL:             rawURL,
			})
		}

		if len(streams) > 0 {
			streams = filterOutAudioOnlyWhenVideoExists(streams)
			sortVideoStreams(streams, codecOrder, opts.MaxResolution)
			return videoStreamSelection{
				streams:             streams,
				legacy:              false,
				skippedOffAllowlist: skippedOffAllowlist,
				skippedHLS:          skippedHLS,
			}
		}
	}

	// Legacy / fallback stream collection ONLY when playback_list yielded 0 valid allowlisted MP4 streams (weibo.md §4.5 #2).
	// Collect and merge legacy media_info fields, media_info.urls, page_info.urls, and media_info.video_details
	// together before ranking so low-res legacy fields never short-circuit higher-resolution entries,
	// and never allow off-allowlist legacy hosts to shadow allowlisted Weibo CDN streams.
	fallbackByURL := make(map[string]int)
	legacyStreams := make([]VideoStream, 0, 16)
	addCandidate := func(cand VideoStream) {
		if !isAllowedStreamURL(cand.URL) {
			return
		}
		if idx, exists := fallbackByURL[cand.URL]; exists {
			if videoStreamMetadataRicher(cand, legacyStreams[idx]) {
				legacyStreams[idx] = cand
			}
			return
		}
		fallbackByURL[cand.URL] = len(legacyStreams)
		legacyStreams = append(legacyStreams, cand)
	}

	if mi != nil {
		legacyFields := []struct {
			label string
			url   string
			codec string
			tier  int
		}{
			{label: "mp4_4k_mp4", url: mi.MP44KMP4, codec: "avc", tier: 2160},
			{label: "hevc_mp4_4k", url: mi.HEVCMP44K, codec: "hevc", tier: 2160},
			{label: "mp4_2k_mp4", url: mi.MP42KMP4, codec: "avc", tier: 1440},
			{label: "hevc_mp4_2k", url: mi.HEVCMP42K, codec: "hevc", tier: 1440},
			{label: "mp4_1080p_mp4", url: mi.MP41080P, codec: "avc", tier: 1080},
			{label: "hevc_mp4_1080p", url: mi.HEVCMP41080P, codec: "hevc", tier: 1080},
			{label: "h265_mp4_1080p", url: mi.H265MP41080P, codec: "hevc", tier: 1080},
			{label: "mp4_720p_mp4", url: mi.MP4720P, codec: "avc", tier: 720},
			{label: "mp4_hd_mp4", url: mi.MP4HDMP4, codec: "avc", tier: 720},
			{label: "mp4_hd_url", url: mi.MP4HDURL, codec: "avc", tier: 720},
			{label: "stream_url_hd", url: mi.StreamURLHD, codec: "avc", tier: 720},
			{label: "hevc_mp4_720p", url: mi.HEVCMP4720P, codec: "hevc", tier: 720},
			{label: "hevc_mp4_hd", url: mi.HEVCMP4HD, codec: "hevc", tier: 720},
			{label: "h265_mp4_hd", url: mi.H265MP4HD, codec: "hevc", tier: 720},
			{label: "mp4_sd_url", url: mi.MP4SDURL, codec: "avc", tier: 480},
			{label: "mp4_ld_mp4", url: mi.MP4LDMP4, codec: "avc", tier: 360},
			{label: "stream_url", url: mi.StreamURL, codec: "avc", tier: 480},
			{label: "replay_hd", url: mi.ReplayHD, codec: "avc", tier: 720},
			{label: "replay_ld", url: mi.ReplayLD, codec: "avc", tier: 360},
			{label: "h265_mp4_ld", url: mi.H265MP4LD, codec: "hevc", tier: 360},
		}
		for _, lf := range legacyFields {
			u := normalizeWeiboMediaURL(lf.url, c.allowLocalhost)
			if !isAllowedStreamURL(u) {
				if u != "" && isNonProgressiveVideoURL(u) {
					prio := 200
					if lf.label == "replay_hd" {
						prio = 250
					}
					addHLSCand(u, "", "", prio, lf.tier, 0, 0)
				}
				continue
			}
			w, h, qLabel, detectedCodec := inferLegacyVideoMetadata(u, lf.label, lf.codec)
			shortEdge := normalizeResolutionTier(w, h, lf.tier, qLabel, "")
			fps := inferFPSFromLabel(qLabel + " " + lf.label)
			dr := detectWeiboDynamicRange(qLabel + " " + lf.label)
			addCandidate(VideoStream{
				Label:        lf.label,
				QualityIndex: shortEdge,
				QualityLabel: resolutionTierLabel(shortEdge),
				ShortEdge:    shortEdge,
				Width:        w,
				Height:       h,
				FPS:          fps,
				DurationSec:  mediaDur,
				Codec:        detectedCodec,
				DynamicRange: dr,
				URL:          u,
			})
		}
		miURLStreams, miURLOff, miURLHLS, miURLHLSCands := collectComponentVideoStreamsWithDetails(mi.URLs, mediaDur, c.allowLocalhost)
		if miURLOff {
			skippedOffAllowlist = true
		}
		if miURLHLS {
			skippedHLS = true
		}
		for _, hc := range miURLHLSCands {
			addHLSCand(hc.url, "", "", 150, hc.tier, hc.pixels, hc.bitrate)
		}
		for _, s := range miURLStreams {
			addCandidate(s)
		}
		vdStreams, vdOff, vdHLS, vdHLSCands := parseVideoDetailsStreamsWithDetails(mi.VideoDetails, mediaDur, c.allowLocalhost)
		if vdOff {
			skippedOffAllowlist = true
		}
		if vdHLS {
			skippedHLS = true
		}
		for _, hc := range vdHLSCands {
			addHLSCand(hc.url, "", "", 160, hc.tier, hc.pixels, hc.bitrate)
		}
		for _, s := range vdStreams {
			addCandidate(s)
		}
	}
	pageURLStreams, pageURLOff, pageURLHLS, pageURLHLSCands := collectComponentVideoStreamsWithDetails(pageURLs, mediaDur, c.allowLocalhost)
	if pageURLOff {
		skippedOffAllowlist = true
	}
	if pageURLHLS {
		skippedHLS = true
	}
	for _, hc := range pageURLHLSCands {
		addHLSCand(hc.url, "", "", 140, hc.tier, hc.pixels, hc.bitrate)
	}
	for _, s := range pageURLStreams {
		addCandidate(s)
	}

	if len(legacyStreams) > 0 {
		legacyStreams = filterOutAudioOnlyWhenVideoExists(legacyStreams)
		sortVideoStreams(legacyStreams, codecOrder, opts.MaxResolution)
		return videoStreamSelection{
			streams:             legacyStreams,
			legacy:              true,
			skippedOffAllowlist: skippedOffAllowlist,
			skippedHLS:          skippedHLS,
		}
	}
	return videoStreamSelection{
		skippedOffAllowlist: skippedOffAllowlist,
		skippedHLS:          skippedHLS,
		hlsURLs:             rankHLSCandidates(hlsCands),
	}
}

func isExplicitWeiboAudioOnlyStream(w, h, fps int, videoCodec, audioCodec, mime string) bool {
	if w > 0 || h > 0 || fps > 0 || strings.TrimSpace(videoCodec) != "" {
		return false
	}
	return strings.TrimSpace(audioCodec) != "" || strings.EqualFold(strings.TrimSpace(mime), "audio/mp4")
}

func detectWeiboAudioCodec(audioCodec string) string {
	ac := strings.ToLower(strings.TrimSpace(audioCodec))
	if strings.HasPrefix(ac, "mp4a") || strings.Contains(ac, "aac") {
		return "aac"
	}
	if ac != "" {
		return ac
	}
	return "aac"
}

// normalizeWeiboBitrateToBps converts Weibo play_info.bitrate into bits-per-second.
// Weibo's statuses/show playback_list reports bitrate in kbps on many older/migrated
// streams (e.g. 794 for a 794 kbps 720p MP4, 23 for a 23 kbps audio-only stream) while
// newer payloads or synthetic fixtures may report bps directly.
func normalizeWeiboBitrateToBps(rawBitrate, size int64, durSec float64, hasVideoDims bool) int64 {
	if rawBitrate <= 0 {
		return 0
	}
	if size > 0 && durSec > 0 {
		impliedBps := float64(size) * 8.0 / durSec
		if rawBitrate < 100_000 && impliedBps/float64(rawBitrate) >= 50 {
			return rawBitrate * 1000
		}
		return rawBitrate
	}
	if hasVideoDims && rawBitrate < 50_000 {
		return rawBitrate * 1000
	}
	if !hasVideoDims && rawBitrate < 8_000 {
		return rawBitrate * 1000
	}
	return rawBitrate
}

func filterOutAudioOnlyWhenVideoExists(streams []VideoStream) []VideoStream {
	hasVideo := false
	for _, s := range streams {
		if !s.AudioOnly {
			hasVideo = true
			break
		}
	}
	if !hasVideo {
		return streams
	}
	filtered := make([]VideoStream, 0, len(streams))
	for _, s := range streams {
		if !s.AudioOnly {
			filtered = append(filtered, s)
		}
	}
	return filtered
}

func videoStreamMetadataRicher(cand, cur VideoStream) bool {
	if cand.ShortEdge != cur.ShortEdge {
		return cand.ShortEdge > cur.ShortEdge
	}
	if (cand.Width * cand.Height) != (cur.Width * cur.Height) {
		return cand.Width*cand.Height > cur.Width*cur.Height
	}
	if dynamicRangeRank(cand.DynamicRange) != dynamicRangeRank(cur.DynamicRange) {
		return dynamicRangeRank(cand.DynamicRange) > dynamicRangeRank(cur.DynamicRange)
	}
	if cand.FPS != cur.FPS {
		return cand.FPS > cur.FPS
	}
	if cand.Bitrate != cur.Bitrate {
		return cand.Bitrate > cur.Bitrate
	}
	return cand.Size > cur.Size
}

func collectComponentVideoStreams(urls map[string]string, durSec int, allowLocalhost bool) []VideoStream {
	streams, _, _ := collectComponentVideoStreamsWithStatus(urls, durSec, allowLocalhost)
	return streams
}

func collectComponentVideoStreamsWithStatus(urls map[string]string, durSec int, allowLocalhost bool) ([]VideoStream, bool, bool) {
	streams, skippedOff, skippedHLS, _ := collectComponentVideoStreamsWithDetails(urls, durSec, allowLocalhost)
	return streams, skippedOff, skippedHLS
}

func collectComponentVideoStreamsWithDetails(urls map[string]string, durSec int, allowLocalhost bool) ([]VideoStream, bool, bool, []hlsCandidate) {
	if len(urls) == 0 {
		return nil, false, false, nil
	}
	transport := site.WeiboMediaTransport("", allowLocalhost)
	seenURL := make(map[string]bool, len(urls))
	streams := make([]VideoStream, 0, len(urls))
	var hlsCands []hlsCandidate
	skippedOffAllowlist := false
	skippedHLS := false

	// Sort map keys deterministically before building candidate slice.
	labels := make([]string, 0, len(urls))
	for k := range urls {
		labels = append(labels, k)
	}
	sort.Strings(labels)

	for _, label := range labels {
		u := normalizeWeiboMediaURL(urls[label], allowLocalhost)
		if u == "" || seenURL[u] {
			continue
		}
		seenURL[u] = true
		if isNonProgressiveVideoURL(u) {
			if transport.ValidateURL(u) != nil {
				skippedOffAllowlist = true
			} else {
				skippedHLS = true
				if isDownloadableHLSURL(u, "", "") {
					w, h, urlLabel, _ := inferLegacyVideoMetadata(u, label, "avc")
					tier := normalizeResolutionTier(w, h, 0, strings.TrimSpace(label+" "+urlLabel), label)
					hlsCands = append(hlsCands, hlsCandidate{
						url:      u,
						priority: 150,
						tier:     tier,
						pixels:   w * h,
						order:    len(hlsCands),
					})
				}
			}
			continue
		}
		w, h, urlLabel, urlCodec := inferLegacyVideoMetadata(u, label, "avc")
		combinedLabel := strings.TrimSpace(label)
		if urlLabel != "" && !strings.EqualFold(urlLabel, combinedLabel) {
			combinedLabel = strings.TrimSpace(combinedLabel + " " + urlLabel)
		}
		tier := normalizeResolutionTier(w, h, 0, combinedLabel, label)
		qIdx := tier
		if qIdx == 720 && strings.Contains(label, "超清") && inferExplicitNumericResolution(combinedLabel) == 0 {
			qIdx = 721
		}
		codec := detectWeiboVideoCodec("", combinedLabel)
		if codec == "avc" && urlCodec != "" && urlCodec != "avc" {
			codec = urlCodec
		}
		fps := inferFPSFromLabel(combinedLabel)
		dr := detectWeiboDynamicRange(combinedLabel)
		qLabel := strings.TrimSpace(label)
		if qLabel == "" && tier > 0 {
			qLabel = resolutionTierLabel(tier)
		}
		streams = append(streams, VideoStream{
			Label:        label,
			QualityIndex: qIdx,
			QualityLabel: qLabel,
			ShortEdge:    tier,
			Width:        w,
			Height:       h,
			FPS:          fps,
			DurationSec:  durSec,
			Codec:        codec,
			DynamicRange: dr,
			URL:          u,
		})
	}
	return streams, skippedOffAllowlist, skippedHLS, hlsCands
}

func parseComponentVideoStreams(urls map[string]string, streamHD, streamURL string, durSec int, opts StreamSelectOptions, allowLocalhost bool) []VideoStream {
	streams, _ := parseComponentVideoStreamsWithStatus(urls, streamHD, streamURL, durSec, opts, allowLocalhost)
	return streams
}

func parseComponentVideoStreamsWithStatus(urls map[string]string, streamHD, streamURL string, durSec int, opts StreamSelectOptions, allowLocalhost bool) ([]VideoStream, bool) {
	sel := parseComponentVideoStreamsWithDetails(urls, streamHD, streamURL, durSec, opts, allowLocalhost)
	return sel.streams, sel.skippedHLS
}

func parseComponentVideoStreamsWithDetails(urls map[string]string, streamHD, streamURL string, durSec int, opts StreamSelectOptions, allowLocalhost bool) videoStreamSelection {
	codecOrder := normalizeWeiboCodecOrder(opts)
	transport := site.WeiboMediaTransport("", allowLocalhost)
	rawStreams, skippedOff, skippedHLS, hlsCands := collectComponentVideoStreamsWithDetails(urls, durSec, allowLocalhost)
	streams := make([]VideoStream, 0, len(rawStreams))
	for _, s := range rawStreams {
		if transport.ValidateURL(s.URL) == nil {
			streams = append(streams, s)
		}
	}
	seenURL := make(map[string]bool, len(streams)+2)
	for _, s := range streams {
		seenURL[s.URL] = true
	}

	if len(streams) == 0 {
		for _, pair := range []struct {
			label string
			raw   string
			tier  int
		}{
			{"stream_url_hd", streamHD, 720},
			{"stream_url", streamURL, 480},
		} {
			u := normalizeWeiboMediaURL(pair.raw, allowLocalhost)
			if u == "" || seenURL[u] || transport.ValidateURL(u) != nil {
				continue
			}
			if isNonProgressiveVideoURL(u) {
				skippedHLS = true
				if isDownloadableHLSURL(u, "", "") {
					hlsCands = append(hlsCands, hlsCandidate{
						url:      u,
						priority: 120,
						tier:     pair.tier,
						order:    len(hlsCands),
					})
				}
				continue
			}
			seenURL[u] = true
			w, h, qLabel, codec := inferLegacyVideoMetadata(u, pair.label, "avc")
			tier := normalizeResolutionTier(w, h, pair.tier, qLabel, "")
			fps := inferFPSFromLabel(qLabel + " " + pair.label)
			dr := detectWeiboDynamicRange(qLabel + " " + pair.label)
			streams = append(streams, VideoStream{
				Label:        pair.label,
				QualityIndex: tier,
				QualityLabel: resolutionTierLabel(tier),
				ShortEdge:    tier,
				Width:        w,
				Height:       h,
				FPS:          fps,
				DurationSec:  durSec,
				Codec:        codec,
				DynamicRange: dr,
				URL:          u,
			})
		}
	}

	if len(streams) > 0 {
		sortVideoStreams(streams, codecOrder, opts.MaxResolution)
		return videoStreamSelection{
			streams:             streams,
			skippedOffAllowlist: skippedOff,
			skippedHLS:          skippedHLS,
		}
	}
	return videoStreamSelection{
		skippedOffAllowlist: skippedOff,
		skippedHLS:          skippedHLS,
		hlsURLs:             rankHLSCandidates(hlsCands),
	}
}

func parseVideoDetailsStreams(raw json.RawMessage, durSec int, allowLocalhost bool) []VideoStream {
	streams, _, _ := parseVideoDetailsStreamsWithStatus(raw, durSec, allowLocalhost)
	return streams
}

func parseVideoDetailsStreamsWithStatus(raw json.RawMessage, durSec int, allowLocalhost bool) ([]VideoStream, bool, bool) {
	streams, skippedOff, skippedHLS, _ := parseVideoDetailsStreamsWithDetails(raw, durSec, allowLocalhost)
	return streams, skippedOff, skippedHLS
}

func parseVideoDetailsStreamsWithDetails(raw json.RawMessage, durSec int, allowLocalhost bool) ([]VideoStream, bool, bool, []hlsCandidate) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false, false, nil
	}
	transport := site.WeiboMediaTransport("", allowLocalhost)
	skippedOffAllowlist := false
	skippedHLS := false
	var hlsCands []hlsCandidate
	type detailEntry struct {
		URL             string               `json:"url"`
		Label           string               `json:"label"`
		QualityLabel    string               `json:"quality_label"`
		QualityDesc     string               `json:"quality_desc"`
		QualityIndex    json.RawMessage      `json:"quality_index"`
		Mime            string               `json:"mime"`
		Protocol        string               `json:"protocol"`
		Width           json.RawMessage      `json:"width"`
		Height          json.RawMessage      `json:"height"`
		FPS             json.RawMessage      `json:"fps"`
		Bitrate         json.RawMessage      `json:"bitrate"`
		Size            json.RawMessage      `json:"size"`
		Duration        json.RawMessage      `json:"duration"`
		VideoCodec      string               `json:"video_codecs"`
		AudioCodec      string               `json:"audio_codecs"`
		AudioSampleRate json.RawMessage      `json:"audio_sample_rate"`
		AudioChannels   json.RawMessage      `json:"audio_channels"`
		PlayInfo        *rawPlaybackPlayInfo `json:"play_info"`
	}
	var out []VideoStream
	buildFromEntry := func(fallbackLabel string, e detailEntry) {
		rawURL := strings.TrimSpace(e.URL)
		mime := strings.ToLower(strings.TrimSpace(e.Mime))
		proto := strings.ToLower(strings.TrimSpace(e.Protocol))
		w := parseJSONInt(e.Width)
		h := parseJSONInt(e.Height)
		fps := int(parseJSONFloat64(e.FPS) + 0.5)
		bitrate := parseJSONInt64(e.Bitrate)
		size := parseJSONInt64(e.Size)
		dur := int(parseJSONFloat64(e.Duration) + 0.5)
		vCodec := strings.TrimSpace(e.VideoCodec)
		aCodec := strings.TrimSpace(e.AudioCodec)
		aRate := parseJSONInt(e.AudioSampleRate)
		aChan := parseJSONInt(e.AudioChannels)
		dr := ""
		if e.PlayInfo != nil {
			if rawURL == "" {
				rawURL = strings.TrimSpace(e.PlayInfo.URL)
			}
			if mime == "" {
				mime = strings.ToLower(strings.TrimSpace(e.PlayInfo.Mime))
			}
			if proto == "" {
				proto = strings.ToLower(strings.TrimSpace(e.PlayInfo.Protocol))
			}
			if w == 0 {
				w = parseJSONInt(e.PlayInfo.Width)
			}
			if h == 0 {
				h = parseJSONInt(e.PlayInfo.Height)
			}
			if fps == 0 {
				fps = int(parseJSONFloat64(e.PlayInfo.FPS) + 0.5)
			}
			if bitrate == 0 {
				bitrate = parseJSONInt64(e.PlayInfo.Bitrate)
			}
			if size == 0 {
				size = parseJSONInt64(e.PlayInfo.Size)
			}
			if dur == 0 {
				dur = int(parseJSONFloat64(e.PlayInfo.Duration) + 0.5)
			}
			if vCodec == "" {
				vCodec = strings.TrimSpace(e.PlayInfo.VideoCodec)
			}
			if aCodec == "" {
				aCodec = strings.TrimSpace(e.PlayInfo.AudioCodec)
			}
			if aRate == 0 {
				aRate = parseJSONInt(e.PlayInfo.AudioSampleRate)
			}
			if aChan == 0 {
				aChan = parseJSONInt(e.PlayInfo.AudioChannels)
			}
			if e.PlayInfo.Extension != nil && e.PlayInfo.Extension.TranscodeInfo != nil {
				dr = strings.TrimSpace(e.PlayInfo.Extension.TranscodeInfo.OriginVideoDR)
			}
		}
		u := normalizeWeiboMediaURL(rawURL, allowLocalhost)
		if u == "" {
			return
		}
		label := strings.TrimSpace(e.Label)
		if label == "" {
			label = strings.TrimSpace(fallbackLabel)
		}
		if strings.Contains(strings.ToLower(label), "scrubber") {
			return
		}
		if isNonProgressiveVideoURL(u) || isNonProgressiveVideoMimeOrProtocol(mime, proto) {
			if transport.ValidateURL(u) != nil {
				skippedOffAllowlist = true
			} else {
				skippedHLS = true
				if isDownloadableHLSURL(u, mime, proto) {
					tier := normalizeResolutionTier(w, h, parseJSONInt(e.QualityIndex), label, e.QualityLabel)
					hlsCands = append(hlsCands, hlsCandidate{
						url:      u,
						priority: 160,
						tier:     tier,
						pixels:   w * h,
						bitrate:  bitrate,
						order:    len(hlsCands),
					})
				}
			}
			return
		}
		if mime != "" && mime != "video/mp4" && mime != "audio/mp4" {
			return
		}
		if proto != "" && proto != "general" && proto != "http" && proto != "https" {
			return
		}
		if dur == 0 {
			dur = durSec
		}
		audioOnly := isExplicitWeiboAudioOnlyStream(w, h, fps, vCodec, aCodec, mime)
		bitrate = normalizeWeiboBitrateToBps(bitrate, size, float64(dur), !audioOnly && (w > 0 || h > 0))
		uw, uh, urlLabel, urlCodec := inferLegacyVideoMetadata(u, label, "avc")
		if !audioOnly {
			if w == 0 {
				w = uw
			}
			if h == 0 {
				h = uh
			}
		}
		combined := strings.TrimSpace(label + " " + e.QualityLabel + " " + e.QualityDesc + " " + urlLabel)
		qIdx := parseJSONInt(e.QualityIndex)
		var tier int
		var codec string
		var qLabel string
		if audioOnly {
			tier = 0
			codec = detectWeiboAudioCodec(aCodec)
			qLabel = "音频"
		} else {
			tier = normalizeResolutionTier(w, h, qIdx, combined, e.QualityLabel)
			if qIdx == 0 {
				qIdx = tier
			}
			if fps == 0 {
				fps = inferFPSFromLabel(combined)
			}
			if dr == "" {
				dr = detectWeiboDynamicRange(combined)
			}
			codec = detectWeiboVideoCodec(vCodec, combined)
			if codec == "avc" && urlCodec != "" && urlCodec != "avc" {
				codec = urlCodec
			}
			qLabel = strings.TrimSpace(e.QualityLabel)
			if qLabel == "" && tier > 0 {
				qLabel = resolutionTierLabel(tier)
			}
		}
		out = append(out, VideoStream{
			Label:           label,
			QualityIndex:    qIdx,
			QualityLabel:    qLabel,
			QualityDesc:     strings.TrimSpace(e.QualityDesc),
			ShortEdge:       tier,
			Width:           w,
			Height:          h,
			FPS:             fps,
			Bitrate:         bitrate,
			Size:            size,
			DurationSec:     dur,
			Codec:           codec,
			VideoCodec:      vCodec,
			AudioCodec:      aCodec,
			AudioSampleRate: aRate,
			AudioChannels:   aChan,
			DynamicRange:    dr,
			AudioOnly:       audioOnly,
			URL:             u,
		})
	}

	switch trimmed[0] {
	case '[':
		var list []detailEntry
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if dec.Decode(&list) == nil {
			for _, e := range list {
				buildFromEntry("", e)
			}
		}
	case '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal(trimmed, &obj) == nil {
			keys := make([]string, 0, len(obj))
			for k := range obj {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				val := bytes.TrimSpace(obj[k])
				if len(val) == 0 {
					continue
				}
				if val[0] == '"' {
					if uStr := parseJSONString(val); uStr != "" {
						buildFromEntry(k, detailEntry{URL: uStr, Label: k})
					}
					continue
				}
				if val[0] == '{' {
					var e detailEntry
					dec := json.NewDecoder(bytes.NewReader(val))
					dec.UseNumber()
					if dec.Decode(&e) == nil {
						buildFromEntry(k, e)
					}
				}
			}
		}
	}
	return out, skippedOffAllowlist, skippedHLS, hlsCands
}

func dynamicRangeRank(dr string) int {
	lower := strings.ToLower(strings.TrimSpace(dr))
	if lower == "" || lower == "sdr" {
		return 0
	}
	if strings.Contains(lower, "dolby") || strings.Contains(lower, "dvh") || strings.Contains(lower, "hdr10+") || lower == "dv" {
		return 2
	}
	if strings.Contains(lower, "hdr") || strings.Contains(lower, "hlg") || strings.Contains(lower, "pq") {
		return 1
	}
	return 0
}

func detectWeiboDynamicRange(s string) string {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" {
		return ""
	}
	if strings.Contains(lower, "dolby") || strings.Contains(lower, "dvh1") || strings.Contains(lower, "dvhe") {
		return "DOLBY_VISION"
	}
	if strings.Contains(lower, "hdr10+") {
		return "HDR10+"
	}
	if strings.Contains(lower, "hdr") || strings.Contains(lower, "hlg") {
		return "HDR"
	}
	return ""
}

func sortVideoStreams(streams []VideoStream, codecOrder []string, maxRes int) {
	if len(codecOrder) == 0 {
		codecOrder = []string{"avc"}
	}
	// If maxRes cap is set and at least one stream satisfies it, prioritize streams <= maxRes first.
	hasWithinCap := false
	if maxRes > 0 {
		for _, s := range streams {
			if s.ShortEdge > 0 && s.ShortEdge <= maxRes {
				hasWithinCap = true
				break
			}
		}
	}
	sort.SliceStable(streams, func(i, j int) bool {
		a, b := streams[i], streams[j]
		// 0. Streams with video always outrank audio-only streams.
		if a.AudioOnly != b.AudioOnly {
			return !a.AudioOnly
		}
		if a.AudioOnly && b.AudioOnly {
			if a.Size != b.Size {
				return a.Size > b.Size
			}
			if a.Bitrate != b.Bitrate {
				return a.Bitrate > b.Bitrate
			}
			return a.QualityIndex > b.QualityIndex
		}
		if hasWithinCap {
			aIn := a.ShortEdge > 0 && a.ShortEdge <= maxRes
			bIn := b.ShortEdge > 0 && b.ShortEdge <= maxRes
			if aIn != bIn {
				return aIn
			}
		}
		// 1. Short-edge resolution tier descending (2160 > 1440 > 1080 > 720 > 480 > 360).
		if a.ShortEdge != b.ShortEdge {
			return a.ShortEdge > b.ShortEdge
		}
		// 2. DynamicRange (HDR > SDR) outranks opaque quality_index within the same tier.
		aDR, bDR := dynamicRangeRank(a.DynamicRange), dynamicRangeRank(b.DynamicRange)
		if aDR != bDR {
			return aDR > bDR
		}
		// 3. FPS descending (e.g. 1080p60 beats 1080p30 regardless of quality_index/codec).
		if a.FPS != b.FPS {
			return a.FPS > b.FPS
		}
		// 4. quality_index descending.
		if a.QualityIndex != b.QualityIndex {
			return a.QualityIndex > b.QualityIndex
		}
		// 5. Codec preference order within same resolution/HDR/FPS/quality_index tier.
		aCodecRank := weiboCodecOrderRank(a.Codec, codecOrder)
		bCodecRank := weiboCodecOrderRank(b.Codec, codecOrder)
		if aCodecRank != bCodecRank {
			return aCodecRank < bCodecRank
		}
		// 6. Bitrate descending.
		if a.Bitrate != b.Bitrate {
			return a.Bitrate > b.Bitrate
		}
		// 7. Size descending.
		return a.Size > b.Size
	})
}

func normalizeWeiboCodecName(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "hevc", "h265", "h.265", "hev1", "hvc1":
		return "hevc"
	case "av1", "av01":
		return "av1"
	case "avc", "h264", "h.264", "avc1":
		return "avc"
	default:
		return ""
	}
}

func normalizePreferredCodec(pref string) string {
	if c := normalizeWeiboCodecName(pref); c != "" {
		return c
	}
	return "avc"
}

func normalizeWeiboCodecOrder(opts StreamSelectOptions) []string {
	out := make([]string, 0, 3)
	seen := make(map[string]bool, 3)
	add := func(raw string) {
		c := normalizeWeiboCodecName(raw)
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	for _, c := range opts.CodecOrder {
		add(c)
	}
	if len(out) == 0 {
		add(opts.PreferredCodec)
	}
	if len(out) == 0 {
		out = append(out, "avc")
	}
	return out
}

func weiboCodecOrderRank(codec string, order []string) int {
	norm := normalizeWeiboCodecName(codec)
	for i, c := range order {
		if c == norm {
			return i
		}
	}
	return len(order)
}

func isAlphaNumASCII(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func hasCodecToken(s, token string) bool {
	if s == "" || token == "" {
		return false
	}
	for start := 0; start < len(s); {
		idx := strings.Index(s[start:], token)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(token)
		leftOK := pos == 0 || !isAlphaNumASCII(s[pos-1])
		rightOK := end == len(s) || !isAlphaNumASCII(s[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
	return false
}

func detectWeiboVideoCodec(videoCodec, label string) string {
	vc := strings.ToLower(strings.TrimSpace(videoCodec))
	lbl := strings.ToLower(strings.TrimSpace(label))
	if strings.HasPrefix(vc, "av01") || strings.Contains(vc, "av01") || hasCodecToken(vc, "av1") ||
		strings.Contains(lbl, "av01") || hasCodecToken(lbl, "av1") {
		return "av1"
	}
	if strings.HasPrefix(vc, "hev1") || strings.HasPrefix(vc, "hvc1") || strings.Contains(vc, "hevc") || strings.Contains(vc, "h265") ||
		strings.Contains(lbl, "hevc") || strings.Contains(lbl, "h265") || strings.Contains(lbl, "265") {
		return "hevc"
	}
	return "avc"
}

func normalizeResolutionTier(w, h, qualityIdx int, label, qualityLabel string) int {
	if w > 0 && h > 0 {
		shortEdge, longEdge := w, h
		if h < w {
			shortEdge, longEdge = h, w
		}
		switch {
		case shortEdge >= 2100 || (longEdge >= 3800 && shortEdge >= 1500):
			return 2160
		case shortEdge >= 1400 || (longEdge >= 2560 && shortEdge >= 1050):
			return 1440
		case shortEdge >= 1000 || (longEdge >= 1900 && shortEdge >= 720):
			return 1080
		case shortEdge >= 700 || (longEdge >= 1260 && shortEdge >= 480):
			return 720
		case shortEdge >= 460 || (longEdge >= 840 && shortEdge >= 320):
			return 480
		case shortEdge >= 320 || (longEdge >= 620 && shortEdge >= 240):
			return 360
		default:
			return shortEdge
		}
	}
	if t := inferResolutionFromLabel(label + " " + qualityLabel); t > 0 {
		return t
	}
	if qualityIdx > 0 {
		return qualityIdx
	}
	return 0
}

func inferExplicitNumericResolution(s string) int {
	lower := strings.ToLower(s)
	switch {
	case strings.Contains(lower, "4k") || strings.Contains(lower, "2160"):
		return 2160
	case strings.Contains(lower, "2k") || strings.Contains(lower, "1440"):
		return 1440
	case strings.Contains(lower, "1080"):
		return 1080
	case strings.Contains(lower, "720"):
		return 720
	case strings.Contains(lower, "480"):
		return 480
	case strings.Contains(lower, "360"):
		return 360
	default:
		return 0
	}
}

func inferResolutionFromLabel(s string) int {
	if t := inferExplicitNumericResolution(s); t > 0 {
		return t
	}
	lower := strings.ToLower(s)
	switch {
	case strings.Contains(lower, "原画") || strings.Contains(lower, "蓝光") || strings.Contains(lower, "fhd"):
		return 1080
	case strings.Contains(lower, "_ld") || strings.Contains(lower, "流畅"):
		return 360
	case strings.Contains(lower, "_hd") || strings.Contains(lower, "超清") || strings.Contains(lower, "高清"):
		return 720
	case strings.Contains(lower, "_sd") || strings.Contains(lower, "标清"):
		return 480
	default:
		return 0
	}
}

var (
	reExplicitFPS = regexp.MustCompile(`(?i)(?:^|[^0-9])(120|60|50|30)\s*fps(?:$|[^a-z0-9])`)
	reTierFPS     = regexp.MustCompile(`(?i)(?:4k|2k|2160p?|1440p?|1080p?|720p?)[_\s-]?(120|60|50|30)(?:$|[^0-9])`)
)

func inferFPSFromLabel(s string) int {
	if strings.TrimSpace(s) == "" {
		return 0
	}
	if m := reExplicitFPS.FindStringSubmatch(s); len(m) == 2 {
		if v, err := strconv.Atoi(m[1]); err == nil && v > 0 {
			return v
		}
	}
	if m := reTierFPS.FindStringSubmatch(s); len(m) == 2 {
		if v, err := strconv.Atoi(m[1]); err == nil && v > 0 {
			return v
		}
	}
	return 0
}

func resolutionTierLabel(tier int) string {
	switch tier {
	case 2160:
		return "4K"
	case 1440:
		return "2K"
	case 1080:
		return "1080P"
	case 720:
		return "720P"
	case 480:
		return "480P"
	case 360:
		return "360P"
	default:
		if tier > 0 {
			return fmt.Sprintf("%dP", tier)
		}
		return ""
	}
}

var reTemplateDims = regexp.MustCompile(`(\d{2,4})x(\d{2,4})`)

func inferLegacyVideoMetadata(rawURL, fallbackLabel, fallbackCodec string) (w, h int, qLabel, codec string) {
	qLabel = fallbackLabel
	codec = fallbackCodec
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, 0, qLabel, codec
	}
	q := u.Query()
	if lbl := strings.TrimSpace(q.Get("label")); lbl != "" {
		qLabel = lbl
		codec = detectWeiboVideoCodec("", lbl)
	}
	if tpl := strings.TrimSpace(q.Get("template")); tpl != "" {
		if m := reTemplateDims.FindStringSubmatch(tpl); len(m) == 3 {
			w, _ = strconv.Atoi(m[1])
			h, _ = strconv.Atoi(m[2])
		}
	}
	return w, h, qLabel, codec
}

func extractPagePicURL(rawPagePic json.RawMessage, mi *rawMediaInfo, allowLocalhost bool) string {
	if mi != nil && mi.BigPicInfo != nil {
		for _, v := range []*rawPicVariant{mi.BigPicInfo.Largest, mi.BigPicInfo.Original, mi.BigPicInfo.Large} {
			if v != nil && strings.TrimSpace(v.URL) != "" {
				if cover := allowedWeiboMediaCoverURL(v.URL, allowLocalhost); cover != "" {
					return cover
				}
			}
		}
	}
	t := bytes.TrimSpace(rawPagePic)
	if len(t) > 0 && !bytes.Equal(t, []byte("null")) {
		if t[0] == '"' {
			if s := parseJSONString(t); s != "" {
				if cover := allowedWeiboMediaCoverURL(s, allowLocalhost); cover != "" {
					return cover
				}
			}
		} else if t[0] == '{' {
			var obj struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(t, &obj) == nil && obj.URL != "" {
				if cover := allowedWeiboMediaCoverURL(obj.URL, allowLocalhost); cover != "" {
					return cover
				}
			}
		}
	}
	if mi != nil && mi.PicBig != nil && strings.TrimSpace(mi.PicBig.URL) != "" {
		if cover := allowedWeiboMediaCoverURL(mi.PicBig.URL, allowLocalhost); cover != "" {
			return cover
		}
	}
	return ""
}

func safeCardWebURL(raw string) string {
	return NormalizeWeiboJumpURL(raw, false)
}

// HasSignedQueryMarker reports whether raw contains Weibo ephemeral media signature parameters
// (ssig / Expires / KID) in plain or percent-encoded form.
func HasSignedQueryMarker(raw string) bool {
	return site.HasWeiboSignedQueryMarker(raw)
}

// SafePublicWebURL returns rawURL only when it is an http(s) URL without userinfo and without
// Weibo signed media query markers (safe for persistence in snapshots).
func SafePublicWebURL(rawURL string) string {
	s := safeCardWebURL(rawURL)
	if s == "" || HasSignedQueryMarker(s) {
		return ""
	}
	return s
}

// SafePublicImageURL returns rawURL only when it is an HTTPS sinaimg.cn image URL (or loopback
// in synthetic tests) without userinfo and without ephemeral signature parameters (ssig / Expires / KID).
func SafePublicImageURL(rawURL string) string {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	if HasSignedQueryMarker(u.RawQuery) || HasSignedQueryMarker(s) {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if site.IsLoopbackHost(host) {
		if strings.EqualFold(u.Scheme, "https") || strings.EqualFold(u.Scheme, "http") {
			return s
		}
		return ""
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return ""
	}
	if site.MatchDomainSuffix(host, []string{"sinaimg.cn"}) {
		return s
	}
	return ""
}

func parseURLStruct(items []rawURLStruct, allowLocalhost bool) []URLStructItem {
	if len(items) == 0 {
		return nil
	}
	out := make([]URLStructItem, 0, len(items))
	for _, it := range items {
		shortU := strings.TrimSpace(it.ShortURL)
		longU := strings.TrimSpace(it.LongURL)
		oriU := strings.TrimSpace(it.OriURL)
		if longU == "" {
			longU = oriU
		}
		title := strings.TrimSpace(it.URLTitle)
		var inlinePic string
		if len(it.PicInfos) > 0 {
			keys := make([]string, 0, len(it.PicInfos))
			for k := range it.PicInfos {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				pi := it.PicInfos[k]
				if pi == nil {
					continue
				}
				for _, v := range []*rawPicVariant{pi.Largest, pi.WOriginal, pi.MW2000, pi.Large, pi.Original, pi.BMiddle} {
					if v != nil && strings.TrimSpace(v.URL) != "" {
						inlinePic = promoteSinaimgPreviewToLarge(normalizeWeiboMediaURL(v.URL, allowLocalhost), allowLocalhost)
						break
					}
				}
				if inlinePic != "" {
					break
				}
			}
		}
		if shortU == "" && longU == "" && oriU == "" && title == "" && inlinePic == "" {
			continue
		}
		out = append(out, URLStructItem{
			ShortURL:     shortU,
			LongURL:      longU,
			OriURL:       oriU,
			URLTitle:     title,
			InlinePicURL: inlinePic,
		})
	}
	return out
}

func mergeURLMappings(base, extra []URLStructItem) []URLStructItem {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base))
	out := make([]URLStructItem, 0, len(base)+len(extra))
	for _, item := range base {
		out = append(out, item)
		if item.ShortURL != "" {
			seen[item.ShortURL] = true
		}
	}
	for _, item := range extra {
		if item.ShortURL != "" && seen[item.ShortURL] {
			continue
		}
		out = append(out, item)
		if item.ShortURL != "" {
			seen[item.ShortURL] = true
		}
	}
	return out
}

// restoreShortURLsInText replaces t.cn links in text locally using url_struct without any network requests.
func restoreShortURLsInText(text string, mappings []URLStructItem) string {
	if text == "" || len(mappings) == 0 {
		return text
	}
	out := text
	for _, m := range mappings {
		if m.ShortURL == "" || !strings.Contains(out, m.ShortURL) {
			continue
		}
		replacement := ""
		if m.LongURL != "" && !strings.Contains(strings.ToLower(m.LongURL), "://t.cn/") && !HasSignedQueryMarker(m.LongURL) {
			if m.URLTitle != "" && m.URLTitle != "网页链接" && !strings.Contains(m.LongURL, m.URLTitle) {
				replacement = m.URLTitle + " (" + m.LongURL + ")"
			} else {
				replacement = m.LongURL
			}
		} else if m.URLTitle != "" {
			replacement = m.URLTitle
		}
		if replacement != "" {
			out = strings.ReplaceAll(out, m.ShortURL, replacement)
		}
	}
	return out
}

var (
	reHTMLBreak = regexp.MustCompile(`(?i)<br\s*/?>`)
	reHTMLTag   = regexp.MustCompile(`<[^>]+>`)
)

func stripHTMLText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reHTMLBreak.ReplaceAllString(s, "\n")
	s = reHTMLTag.ReplaceAllString(s, "")
	return strings.TrimSpace(html.UnescapeString(s))
}

func parseWeiboCreatedAt(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	for _, layout := range []string{
		time.RubyDate, // "Mon Jan 02 15:04:05 -0700 2006"
		"Mon Jan _2 15:04:05 -0700 2006",
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Unix()
		}
	}
	return 0
}

func (c *Client) preferredCodec() string {
	c.cbMu.RLock()
	fn := c.prefCodecFn
	c.cbMu.RUnlock()
	if fn != nil {
		if v := strings.TrimSpace(fn()); v != "" {
			return normalizePreferredCodec(v)
		}
	}
	return "avc"
}

// isFullResolutionTier reports whether orderedVariants[priority] is one of the
// original-size pic_infos tiers (largest, original, woriginal, large, mw2000),
// as opposed to the recompressed bmiddle preview or the thumbnail.
func isFullResolutionTier(orderedVariants []*rawPicVariant, priority int, pi *rawPicInfo) bool {
	if pi == nil || priority < 0 || priority >= len(orderedVariants) {
		return false
	}
	v := orderedVariants[priority]
	return v != nil && (v == pi.Largest || v == pi.Original || v == pi.WOriginal || v == pi.Large || v == pi.MW2000)
}

func sinaimgTierSegment(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if !site.MatchDomainSuffix(host, []string{"sinaimg.cn"}) && !site.IsLoopbackHost(host) {
		return ""
	}
	segs := site.SplitCleanPath(u.Path)
	if len(segs) < 2 {
		return ""
	}
	return strings.ToLower(segs[0])
}

func sinaimgURLTierRank(rawURL string) int {
	seg := sinaimgTierSegment(rawURL)
	if seg == "" {
		return 0
	}
	if strings.HasPrefix(seg, "crop.") {
		return 1
	}
	switch seg {
	case "large", "woriginal":
		return 5
	case "mw2000":
		return 4
	case "orj1080", "mw1024":
		return 3
	case "orj960":
		return 2
	case "bmiddle", "mw690", "mw600", "orj480", "orj360", "thumbnail", "thumb150", "thumb180", "thumb300", "wap180", "wap360", "wap720", "small", "square":
		return 1
	default:
		return 0
	}
}

func isOrj960SinaimgURL(rawURL string) bool {
	return sinaimgTierSegment(rawURL) == "orj960"
}

func isOrj1080SinaimgURL(rawURL string) bool {
	return sinaimgTierSegment(rawURL) == "orj1080"
}

func isResizedOrjSinaimgURL(rawURL string) bool {
	seg := sinaimgTierSegment(rawURL)
	return seg == "orj960" || seg == "orj1080"
}

func (c *Client) extractURLStructInlineImages(items []rawURLStruct, rewriter func(picID, rawURL string) (string, bool)) []ImageAsset {
	if len(items) == 0 {
		return nil
	}
	var out []ImageAsset
	for _, it := range items {
		if len(it.PicInfos) == 0 {
			continue
		}
		keys := make([]string, 0, len(it.PicInfos))
		for k := range it.PicInfos {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			pi := it.PicInfos[k]
			if pi == nil {
				continue
			}
			picID := strings.TrimSpace(pi.PicID)
			if picID == "" {
				picID = strings.TrimSpace(k)
			}
			if asset, ok := c.buildImageAsset(len(out)+1, picID, pi, rewriter); ok {
				if promoted := promoteSinaimgPreviewToLarge(asset.URL, c.allowLocalhost); promoted != "" && promoted != asset.URL {
					asset.URL = promoted
					asset.PublicPreviewURL = SafePublicImageURL(promoted)
					asset.Width = 0
					asset.Height = 0
					if asset.Kind != MediaKindGIF && rewriter != nil {
						if rewritten, rOK := rewriter(asset.PicID, promoted); rOK && rewritten != "" && rewritten != promoted {
							asset.WatermarkFreeURL = rewritten
						}
					}
				}
				out = append(out, asset)
			}
		}
	}
	return out
}

func appendUniqueImageAssets(base, extra []ImageAsset) []ImageAsset {
	if len(extra) == 0 {
		return base
	}
	seenPic := make(map[string]bool, len(base)+len(extra))
	seenURL := make(map[string]bool, len(base)+len(extra))
	for _, img := range base {
		if id := strings.TrimSpace(img.PicID); id != "" {
			seenPic[id] = true
		} else if pid, _ := extractPicIDAndExtFromURL(img.URL); pid != "" {
			seenPic[pid] = true
		}
		if u := strings.TrimSpace(img.URL); u != "" {
			seenURL[u] = true
		}
	}
	out := append([]ImageAsset(nil), base...)
	for _, img := range extra {
		id := strings.TrimSpace(img.PicID)
		if id == "" {
			id, _ = extractPicIDAndExtFromURL(img.URL)
		}
		u := strings.TrimSpace(img.URL)
		if (id != "" && seenPic[id]) || (u != "" && seenURL[u]) {
			continue
		}
		if id != "" {
			seenPic[id] = true
		}
		if u != "" {
			seenURL[u] = true
		}
		img.Index = len(out) + 1
		out = append(out, img)
	}
	return out
}
