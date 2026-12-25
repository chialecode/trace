package douyin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/douyin/sign"
)

// Work kinds normalized by the Douyin parser.
const (
	WorkKindVideo       = "video"
	WorkKindNote        = "note"
	WorkKindUnsupported = "unsupported"
)

// Mixed image-note page kinds (douyin.md §6.4 & §11).
const (
	NotePageImage     = "image"
	NotePageLivePhoto = "live_photo"
	NotePageVideo     = "video"
	NotePageUnknown   = "unknown"
)

// StreamSelectOptions controls Douyin VOD stream selection (DEC-043: resolution tier first, then codec).
type StreamSelectOptions struct {
	PreferredCodec string // "avc" (default) or "hevc"
}

// SelectedVODStream describes a normalized non-watermark progressive MP4 stream candidate.
type SelectedVODStream struct {
	URI          string   `json:"uri,omitempty"`
	Tier         int      `json:"tier"`
	QualityLabel string   `json:"qualityLabel"`
	GearName     string   `json:"gearName,omitempty"`
	Codec        string   `json:"codec"` // "avc" or "hevc"
	HDR          bool     `json:"hdr,omitempty"`
	Width        int      `json:"width,omitempty"`
	Height       int      `json:"height,omitempty"`
	FPS          int      `json:"fps,omitempty"`
	BitRate      int64    `json:"bitRate,omitempty"`
	DataSize     int64    `json:"dataSize,omitempty"`
	DurationSec  int      `json:"durationSec,omitempty"`
	NeedSetToken bool     `json:"needSetToken,omitempty"`
	URLs         []string `json:"-"`
}

// NotePage represents one ordered page of a Douyin image/mixed note post.
type NotePage struct {
	Index         int                `json:"index"` // 1-based
	Kind          string             `json:"kind"`  // NotePageImage, NotePageLivePhoto, NotePageVideo, NotePageUnknown
	URI           string             `json:"uri,omitempty"`
	Width         int                `json:"width,omitempty"`
	Height        int                `json:"height,omitempty"`
	ImageURLs     []string           `json:"-"`
	VideoStream   *SelectedVODStream `json:"videoStream,omitempty"`
	OriginalURLs  []string           `json:"-"`
	UnknownKind   bool               `json:"unknownKind,omitempty"`
	UnknownReason string             `json:"unknownReason,omitempty"`
}

// MusicInfo holds background music or original sound metadata attached to a Douyin post.
type MusicInfo struct {
	ID              string   `json:"id,omitempty"`
	Title           string   `json:"title,omitempty"`
	Author          string   `json:"author,omitempty"`
	DurationSec     int      `json:"durationSec,omitempty"`
	IsOriginalSound bool     `json:"isOriginalSound"`
	CoverURL        string   `json:"-"`
	PlayURLs        []string `json:"-"`
}

// WorkStats holds online engagement counts for a Douyin work.
// Note: Douyin Web's statistics.play_count is always a placeholder 0 and is intentionally
// omitted (PlayCount is nil) so TRACE never displays "0 plays" (douyin.md §6.1 & §11).
type WorkStats struct {
	DiggCount    int64  `json:"diggCount"`
	CommentCount int64  `json:"commentCount"`
	CollectCount int64  `json:"collectCount"`
	ShareCount   int64  `json:"shareCount"`
	PlayCount    *int64 `json:"playCount,omitempty"`
}

// AuthorSummary holds normalized creator metadata embedded in works and user profiles.
type AuthorSummary struct {
	SecUID    string `json:"secUid"`
	UID       string `json:"uid,omitempty"`
	UniqueID  string `json:"uniqueId,omitempty"`
	ShortID   string `json:"shortId,omitempty"`
	Nickname  string `json:"nickname"`
	Signature string `json:"signature,omitempty"`
	AvatarURL string `json:"-"`
	RoomID    string `json:"roomId,omitempty"`
	WebRID    string `json:"webRid,omitempty"`
}

// WorkDetail represents a normalized Douyin video or image/mixed note post.
type WorkDetail struct {
	ID                string              `json:"id"`
	Kind              string              `json:"kind"` // WorkKindVideo, WorkKindNote, WorkKindUnsupported
	AwemeType         int                 `json:"awemeType"`
	Title             string              `json:"title"`
	Desc              string              `json:"desc"`
	CreateTime        int64               `json:"createTime"`
	DurationSec       int                 `json:"durationSec,omitempty"`
	IsTop             bool                `json:"isTop,omitempty"`
	IsStory           bool                `json:"isStory,omitempty"`
	PrivateStatus     int                 `json:"privateStatus,omitempty"`
	Author            AuthorSummary       `json:"author"`
	Stats             WorkStats           `json:"stats"`
	CoverURLs         []string            `json:"-"`
	MediaID           string              `json:"mediaId,omitempty"`
	Video             *SelectedVODStream  `json:"video,omitempty"`
	AvailableStreams  []SelectedVODStream `json:"availableStreams,omitempty"`
	OriginalURLs      []string            `json:"-"` // untranscoded source (原画) via the play redirector
	Pages             []NotePage          `json:"pages,omitempty"`
	Music             *MusicInfo          `json:"music,omitempty"`
	Hashtags          []string            `json:"hashtags,omitempty"`
	Links             []site.TextLink     `json:"links,omitempty"`
	Uncacheable       bool                `json:"uncacheable,omitempty"`
	UncacheableReason string              `json:"uncacheableReason,omitempty"`
	CanonicalURL      string              `json:"canonicalUrl"`
}

type rawURLContainer struct {
	URI      string      `json:"uri"`
	URLList  []string    `json:"url_list"`
	Width    int         `json:"width"`
	Height   int         `json:"height"`
	DataSize json.Number `json:"data_size"`
}

type rawDouyinAuthor struct {
	IsBan          json.RawMessage  `json:"is_ban"`
	UID            json.RawMessage  `json:"uid"`
	SecUID         string           `json:"sec_uid"`
	ShortID        string           `json:"short_id"`
	UniqueID       string           `json:"unique_id"`
	Nickname       string           `json:"nickname"`
	Signature      string           `json:"signature"`
	AvatarLarger   *rawURLContainer `json:"avatar_larger"`
	AvatarMedium   *rawURLContainer `json:"avatar_medium"`
	AvatarThumb    *rawURLContainer `json:"avatar_thumb"`
	AwemeCount     int              `json:"aweme_count"`
	FollowerCount  int64            `json:"follower_count"`
	FollowingCount int64            `json:"following_count"`
	TotalFavorited json.RawMessage  `json:"total_favorited"`
	Secret         int              `json:"secret"`
	LiveStatus     int              `json:"live_status"`
	RoomID         json.RawMessage  `json:"room_id"`
	RoomIDStr      string           `json:"room_id_str"`
	RoomData       string           `json:"room_data"`
}

func (a *rawDouyinAuthor) uidString() string {
	if a == nil {
		return ""
	}
	return rawNumberOrString(a.UID)
}

func (a *rawDouyinAuthor) roomIDString() string {
	if a == nil {
		return ""
	}
	if s := strings.TrimSpace(a.RoomIDStr); s != "" && s != "0" {
		return s
	}
	if s := rawNumberOrString(a.RoomID); s != "" && s != "0" {
		return s
	}
	return ""
}

func (a *rawDouyinAuthor) embeddedWebRID() string {
	if a == nil || strings.TrimSpace(a.RoomData) == "" {
		return ""
	}
	var rd struct {
		Owner struct {
			WebRID string `json:"web_rid"`
		} `json:"owner"`
	}
	if err := json.Unmarshal([]byte(a.RoomData), &rd); err == nil {
		return strings.TrimSpace(rd.Owner.WebRID)
	}
	return ""
}

type rawBitRateEntry struct {
	GearName    string           `json:"gear_name"`
	QualityType int              `json:"quality_type"`
	BitRate     int64            `json:"bit_rate"`
	IsBytevc1   int              `json:"is_bytevc1"`
	IsH265      int              `json:"is_h265"`
	HDRType     json.RawMessage  `json:"hdr_type"`
	HDRBit      json.RawMessage  `json:"hdr_bit"`
	FPS         int              `json:"FPS"`
	FPSLower    int              `json:"fps"`
	Format      string           `json:"format"`
	PlayAddr    *rawURLContainer `json:"play_addr"`
}

type rawVideoNode struct {
	Width           int               `json:"width"`
	Height          int               `json:"height"`
	Duration        int64             `json:"duration"`
	Format          string            `json:"format"`
	IsBytevc1       int               `json:"is_bytevc1"`
	EncryptType     int               `json:"encrypt_type"`
	NeedSetToken    bool              `json:"need_set_token"`
	IsNeedSetCookie bool              `json:"is_need_set_cookie"`
	PlayAddr        *rawURLContainer  `json:"play_addr"`
	PlayAddrH264    *rawURLContainer  `json:"play_addr_h264"`
	PlayAddr265     *rawURLContainer  `json:"play_addr_265"`
	BitRate         []rawBitRateEntry `json:"bit_rate"`
	OriginCover     *rawURLContainer  `json:"origin_cover"`
	Cover           *rawURLContainer  `json:"cover"`
	// Note: download_addr & download_suffix_logo_addr are intentionally excluded (watermarked).
}

type rawBitrateImage struct {
	Name         string           `json:"name"`
	BitrateImage *rawURLContainer `json:"bitrate_image"`
	URI          string           `json:"uri"`
	Width        int              `json:"width"`
	Height       int              `json:"height"`
	DataSize     json.Number      `json:"data_size"`
	URLList      []string         `json:"url_list"`
}

type rawNoteImage struct {
	URI                          string            `json:"uri"`
	Width                        int               `json:"width"`
	Height                       int               `json:"height"`
	URLList                      []string          `json:"url_list"`
	WatermarkFreeDownloadURLList []string          `json:"watermark_free_download_url_list"`
	OriginImage                  *rawURLContainer  `json:"origin_image"`
	DisplayImage                 *rawURLContainer  `json:"display_image"`
	BitrateImages                []rawBitrateImage `json:"bitrate_images"`
	DownloadURLList              []string          `json:"download_url_list"` // Watermarked — never selected!
	LivePhotoType                int               `json:"live_photo_type"`
	ClipType                     int               `json:"clip_type"`
	Video                        *rawVideoNode     `json:"video"`
}

type rawMusicNode struct {
	ID               json.RawMessage  `json:"id"`
	IDStr            string           `json:"id_str"`
	Title            string           `json:"title"`
	Author           string           `json:"author"`
	Duration         int              `json:"duration"`
	IsOriginalSound  bool             `json:"is_original_sound"`
	IsOriginal       bool             `json:"is_original"` // Musician flag — never used as IsOriginalSound!
	Extra            string           `json:"extra"`
	OriginalSongURL  string           `json:"original_song_url"`
	OriginalSoundURL string           `json:"original_sound_url"`
	CoverHD          *rawURLContainer `json:"cover_hd"`
	CoverLarge       *rawURLContainer `json:"cover_large"`
	CoverMedium      *rawURLContainer `json:"cover_medium"`
	PlayURL          *rawURLContainer `json:"play_url"`
}

type rawAwemeNode struct {
	AwemeID       string           `json:"aweme_id"`
	AwemeType     int              `json:"aweme_type"`
	MediaType     int              `json:"media_type"`
	Desc          string           `json:"desc"`
	CreateTime    int64            `json:"create_time"`
	Duration      int64            `json:"duration"`
	IsTop         int              `json:"is_top"`
	IsStory       int              `json:"is_story"`
	StoryTTL      int              `json:"story_ttl"`
	Author        *rawDouyinAuthor `json:"author"`
	Video         *rawVideoNode    `json:"video"`
	Images        []rawNoteImage   `json:"images"`
	ImagePostInfo *struct {
		Images    []rawNoteImage `json:"images"`
		ImageList []rawNoteImage `json:"image_list"`
	} `json:"image_post_info"`
	Music      *rawMusicNode `json:"music"`
	Statistics *struct {
		DiggCount    int64 `json:"digg_count"`
		CommentCount int64 `json:"comment_count"`
		CollectCount int64 `json:"collect_count"`
		ShareCount   int64 `json:"share_count"`
		PlayCount    int64 `json:"play_count"`
	} `json:"statistics"`
	Status *struct {
		IsDelete      bool `json:"is_delete"`
		PrivateStatus int  `json:"private_status"`
		IsProhibited  bool `json:"is_prohibited"`
		InReviewing   bool `json:"in_reviewing"`
	} `json:"status"`
	ChargeInfo *struct {
		IsChargeContent bool `json:"is_charge_content"`
		HasPaid         bool `json:"has_paid"`
	} `json:"charge_info"`
	TextExtra []rawTextExtra `json:"text_extra"`
}

type rawTextExtra struct {
	Start       int             `json:"start"`
	End         int             `json:"end"`
	Type        int             `json:"type"`
	UserID      json.RawMessage `json:"user_id"`
	SecUID      string          `json:"sec_uid"`
	HashtagID   json.RawMessage `json:"hashtag_id"`
	HashtagName string          `json:"hashtag_name"`
}

var reDouyinHashtagID = regexp.MustCompile(`^[1-9][0-9]{4,24}$`)

func extractDouyinTextExtraSlice(rawDesc string, start, end int, expectPrefix rune) string {
	if rawDesc == "" || start < 0 || end <= start {
		return ""
	}
	runes := []rune(rawDesc)
	runeSlice := ""
	if end <= len(runes) {
		runeSlice = string(runes[start:end])
	}
	hasSurrogate := false
	for _, r := range runes {
		if r > 0xFFFF {
			hasSurrogate = true
			break
		}
	}
	if hasSurrogate {
		u16 := utf16.Encode(runes)
		if end <= len(u16) {
			u16Slice := string(utf16.Decode(u16[start:end]))
			if expectPrefix != 0 {
				rTrim := strings.TrimSpace(runeSlice)
				uTrim := strings.TrimSpace(u16Slice)
				rHas := strings.HasPrefix(rTrim, string(expectPrefix))
				uHas := strings.HasPrefix(uTrim, string(expectPrefix))
				if uHas && !rHas {
					return u16Slice
				}
			} else if runeSlice == "" {
				return u16Slice
			}
		}
	}
	return runeSlice
}

func extractDouyinMentionLabel(rawDesc string, start, end int) string {
	sub := strings.TrimSpace(extractDouyinTextExtraSlice(rawDesc, start, end, '@'))
	if sub == "" {
		return "@用户"
	}
	sub = strings.Join(strings.Fields(sub), " ")
	if sub == "" || sub == "@" || sub == "＠" {
		return "@用户"
	}
	if strings.HasPrefix(sub, "＠") {
		sub = "@" + strings.TrimSpace(strings.TrimPrefix(sub, "＠"))
	} else if !strings.HasPrefix(sub, "@") {
		sub = "@" + sub
	}
	if sub == "@" {
		return "@用户"
	}
	if utf8.RuneCountInString(sub) > 60 {
		rs := []rune(sub)
		sub = string(rs[:60]) + "…"
	}
	return sub
}

func extractDouyinTextExtra(rawDesc string, extras []rawTextExtra) (hashtags []string, links []site.TextLink) {
	if len(extras) == 0 {
		return nil, nil
	}
	seenTags := make(map[string]bool, len(extras))
	for _, te := range extras {
		tag := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(te.HashtagName), "#＃"))
		if tag != "" && !seenTags[tag] {
			seenTags[tag] = true
			hashtags = append(hashtags, tag)
		}
	}

	type indexedExtra struct {
		te       rawTextExtra
		hasRange bool
	}
	ordered := make([]indexedExtra, 0, len(extras))
	for _, te := range extras {
		ordered = append(ordered, indexedExtra{
			te:       te,
			hasRange: te.Start >= 0 && te.End > te.Start,
		})
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].hasRange != ordered[j].hasRange {
			return ordered[i].hasRange
		}
		if ordered[i].hasRange && ordered[i].te.Start != ordered[j].te.Start {
			return ordered[i].te.Start < ordered[j].te.Start
		}
		return false
	})

	seenLinks := make(map[string]bool, len(ordered))
	appendLink := func(label, targetURL string) {
		label = strings.TrimSpace(label)
		targetURL = strings.TrimSpace(targetURL)
		if label == "" || targetURL == "" {
			return
		}
		key := label + "\x00" + targetURL
		if seenLinks[key] {
			return
		}
		seenLinks[key] = true
		links = append(links, site.TextLink{
			Label: label,
			URL:   targetURL,
		})
	}

	for _, item := range ordered {
		te := item.te
		isHashtag := te.Type == 1 || (te.Type == 0 && strings.TrimSpace(te.SecUID) == "" && strings.TrimSpace(te.HashtagName) != "")
		if isHashtag {
			tag := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(te.HashtagName), "#＃"))
			if tag == "" && item.hasRange {
				sub := strings.TrimSpace(extractDouyinTextExtraSlice(rawDesc, te.Start, te.End, '#'))
				tag = strings.TrimSpace(strings.TrimLeft(sub, "#＃"))
			}
			tag = strings.Join(strings.Fields(tag), " ")
			if tag == "" {
				continue
			}
			if utf8.RuneCountInString(tag) > 80 {
				rs := []rune(tag)
				tag = string(rs[:80])
			}
			label := "#" + tag
			hid := strings.TrimSpace(rawNumberOrString(te.HashtagID))
			var targetURL string
			if reDouyinHashtagID.MatchString(hid) {
				targetURL = "https://www.douyin.com/hashtag/" + hid
			} else {
				targetURL = "https://www.douyin.com/search/" + url.PathEscape(tag) + "?type=general"
			}
			appendLink(label, targetURL)
			continue
		}

		if te.Type == 0 {
			secUID := strings.TrimSpace(te.SecUID)
			if !reValidSecUID.MatchString(secUID) {
				continue
			}
			label := extractDouyinMentionLabel(rawDesc, te.Start, te.End)
			appendLink(label, "https://www.douyin.com/user/"+secUID)
		}
	}

	return hashtags, links
}

// emptyDetailFields only admits a numeric code, explicit nulls and an empty
// filter object. Absent fields and arbitrary server strings stay absent.
func emptyDetailFields(body []byte) string {
	var fields struct {
		Code   *int            `json:"status_code"`
		Work   json.RawMessage `json:"aweme_detail"`
		Filter json.RawMessage `json:"filter_detail"`
	}
	if json.Unmarshal(body, &fields) != nil {
		return ""
	}
	var values []string
	if fields.Code != nil {
		values = append(values, fmt.Sprintf(`"status_code":%d`, *fields.Code))
	}
	if string(fields.Work) == "null" {
		values = append(values, `"aweme_detail":null`)
	}
	switch string(fields.Filter) {
	case "null", "{}":
		values = append(values, `"filter_detail":`+string(fields.Filter))
	}
	if len(values) == 0 {
		return ""
	}
	return "{" + strings.Join(values, ", ") + "}"
}

type awemeDetailEnvelope struct {
	StatusCode   int           `json:"status_code"`
	StatusMsg    string        `json:"status_msg"`
	AwemeDetail  *rawAwemeNode `json:"aweme_detail"`
	FilterDetail *struct {
		AwemeID      string `json:"aweme_id"`
		FilterReason string `json:"filter_reason"`
		Notice       string `json:"notice"`
		DetailMsg    string `json:"detail_msg"`
	} `json:"filter_detail"`
}

const (
	selfSeeUnderReviewMinAge = -300 * time.Second
	selfSeeUnderReviewMaxAge = 7200 * time.Second
)

// decodeAwemePublishTime extracts the approximate Unix-second publish timestamp
// encoded in the upper 32 bits of a 64-bit Douyin aweme_id (douyin.md §5.1).
func decodeAwemePublishTime(awemeID string) (time.Time, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(awemeID), 10, 64)
	if err != nil || id <= 0 {
		return time.Time{}, false
	}
	sec := id >> 32
	if sec <= 0 {
		return time.Time{}, false
	}
	return time.Unix(sec, 0).UTC(), true
}

type transientUnavailableError struct {
	err *site.Error
}

func (e *transientUnavailableError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *transientUnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// IsTransientUnavailable marks a temporary unavailable error (such as a newly
// published Douyin work still under platform review) so automatic background
// pipelines defer it to retry/backlog instead of permanently dropping the work.
func (e *transientUnavailableError) IsTransientUnavailable() bool {
	return e != nil && e.err != nil
}

func isNewlyPublishedSelfSee(filterReason, awemeID string, now time.Time) bool {
	if !strings.EqualFold(strings.TrimSpace(filterReason), "status_self_see") {
		return false
	}
	pubTime, ok := decodeAwemePublishTime(awemeID)
	if !ok {
		return false
	}
	age := now.Sub(pubTime)
	return age >= selfSeeUnderReviewMinAge && age <= selfSeeUnderReviewMaxAge
}

// GetWorkDetail fetches and parses a single Douyin video or mixed image-note post via aweme/detail.
func (c *Client) GetWorkDetail(ctx context.Context, awemeID string, opts StreamSelectOptions) (*WorkDetail, error) {
	awemeID = strings.TrimSpace(awemeID)
	if !reWorkIDDigits.MatchString(awemeID) {
		return nil, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的抖音作品 ID",
		}
	}

	params := c.profile.CommonWebParams(c.WebID(), "", sign.Pair{Key: "aweme_id", Value: awemeID})
	rawResp, err := c.doAPIRequest(ctx, apiRequestSpec{
		endpoint:    c.endpoints.AwemeDetail,
		referer:     DefaultReferer,
		params:      params,
		requireSign: true,
	})
	if err != nil {
		return nil, err
	}

	var env awemeDetailEnvelope
	dec := json.NewDecoder(bytes.NewReader(rawResp.body))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: c.endpoints.AwemeDetail,
			Message:  "解析抖音作品详情 JSON 失败",
			Err:      err,
		}
	}

	// Distinguish business filter_detail vs silent risk-control empty aweme_detail (douyin.md §6.1 & §9.1).
	if env.AwemeDetail == nil {
		if env.FilterDetail != nil {
			if strings.EqualFold(strings.TrimSpace(env.FilterDetail.FilterReason), StoryFilterReason) &&
				c.canAttemptAppStoryFallback() {
				return c.getStory25WorkDetail(ctx, awemeID, opts)
			}
			reason := firstNonEmpty(env.FilterDetail.DetailMsg, env.FilterDetail.Notice, env.FilterDetail.FilterReason)
			if reason != "" {
				now := time.Now()
				if c.nowFn != nil {
					now = c.nowFn()
				}
				if isNewlyPublishedSelfSee(env.FilterDetail.FilterReason, awemeID, now) {
					return nil, &transientUnavailableError{
						err: &site.Error{
							Site:     site.Douyin,
							Kind:     site.ErrKindUnavailable,
							Endpoint: c.endpoints.AwemeDetail,
							Message:  "该作品可能刚发布仍在审核中，请几分钟后重试",
						},
					}
				}
				return nil, &site.Error{
					Site:     site.Douyin,
					Kind:     site.ErrKindUnavailable,
					Endpoint: c.endpoints.AwemeDetail,
					Message:  "该抖音作品当前不可见或已被删除（" + reason + "）",
				}
			}
		}
		se := &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindRiskControl,
			Endpoint: c.endpoints.AwemeDetail,
			Message:  "抖音作品详情载荷为空，疑似触发风控拦截",
		}
		diag := rawResp.diag
		diag.MissingWorkDetail = true
		diag.WorkFields = emptyDetailFields(rawResp.body)
		attachResponseDiag(se, diag)
		c.ReportAutomaticError(ctx, se)
		return nil, se
	}

	if env.AwemeDetail.AwemeID != "" && env.AwemeDetail.AwemeID != awemeID {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindSchemaChanged,
			Endpoint: c.endpoints.AwemeDetail,
			Message:  "抖音返回的作品 ID 与请求不一致",
		}
	}
	if env.AwemeDetail.Status != nil && (env.AwemeDetail.Status.IsDelete || env.AwemeDetail.Status.IsProhibited) {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindUnavailable,
			Endpoint: c.endpoints.AwemeDetail,
			Message:  "该抖音作品已被删除或下架",
		}
	}

	detail, pErr := parseAwemeWork(env.AwemeDetail, opts, c.allowLocalhost, true)
	if pErr != nil {
		return nil, pErr
	}
	attachOriginalSourceURLs(detail, env.AwemeDetail, c.endpoints.PlayOriginal)
	return detail, nil
}

func extractRawNoteImages(node *rawAwemeNode) []rawNoteImage {
	if node == nil {
		return nil
	}
	if len(node.Images) > 0 {
		return node.Images
	}
	if node.ImagePostInfo != nil {
		if len(node.ImagePostInfo.Images) > 0 {
			return node.ImagePostInfo.Images
		}
		if len(node.ImagePostInfo.ImageList) > 0 {
			return node.ImagePostInfo.ImageList
		}
	}
	return nil
}

func attachOriginalSourceURLs(work *WorkDetail, node *rawAwemeNode, playOriginal string) {
	if work == nil || node == nil || work.Uncacheable || strings.TrimSpace(playOriginal) == "" {
		return
	}
	if work.Kind == WorkKindVideo && work.Video != nil {
		work.OriginalURLs = originalSourceURLs(playOriginal, node.Video)
		return
	}
	if work.Kind == WorkKindNote && len(work.Pages) > 0 {
		rawImages := extractRawNoteImages(node)
		for i := 0; i < len(work.Pages) && i < len(rawImages); i++ {
			pg := &work.Pages[i]
			if (pg.Kind == NotePageVideo || pg.Kind == NotePageLivePhoto) && pg.VideoStream != nil && rawImages[i].Video != nil {
				pg.OriginalURLs = originalSourceURLs(playOriginal, rawImages[i].Video)
			}
		}
	}
}

func parseAwemeWork(node *rawAwemeNode, opts StreamSelectOptions, allowLocalhost bool, strictUnsupported bool) (*WorkDetail, error) {
	if node == nil {
		return nil, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindSchemaChanged,
			Message: "作品节点为空",
		}
	}
	id := strings.TrimSpace(node.AwemeID)
	desc := strings.TrimSpace(node.Desc)
	title := deriveWorkTitle(desc, id)

	author := toAuthorSummary(node.Author, allowLocalhost)
	var stats WorkStats
	if node.Statistics != nil {
		stats = WorkStats{
			DiggCount:    node.Statistics.DiggCount,
			CommentCount: node.Statistics.CommentCount,
			CollectCount: node.Statistics.CollectCount,
			ShareCount:   node.Statistics.ShareCount,
			PlayCount:    nil, // Never expose placeholder 0 play_count!
		}
	}

	var privStatus int
	if node.Status != nil {
		privStatus = node.Status.PrivateStatus
	}

	hashtags, links := extractDouyinTextExtra(node.Desc, node.TextExtra)

	uncacheable, uncacheableReason := detectPaidOrEncrypted(node)
	music := parseMusicNode(node.Music, allowLocalhost)

	work := &WorkDetail{
		ID:                id,
		AwemeType:         node.AwemeType,
		Title:             title,
		Desc:              desc,
		CreateTime:        node.CreateTime,
		IsTop:             node.IsTop == 1,
		IsStory:           node.IsStory != 0 || node.StoryTTL > 0,
		PrivateStatus:     privStatus,
		Author:            author,
		Stats:             stats,
		Music:             music,
		Hashtags:          hashtags,
		Links:             links,
		Uncacheable:       uncacheable,
		UncacheableReason: uncacheableReason,
	}

	// CRITICAL RULE (douyin.md §6.1, §6.4, §11):
	// Check images[] (or image_post_info.images[] / image_list[]) FIRST before checking video.play_addr!
	// On note posts, top-level video.play_addr carries background music audio, NOT video!
	rawImages := extractRawNoteImages(node)

	if len(rawImages) > 0 {
		work.Kind = WorkKindNote
		work.CanonicalURL = "https://www.douyin.com/note/" + id
		pages := make([]NotePage, 0, len(rawImages))
		for idx, rawImg := range rawImages {
			page, err := parseNotePage(idx+1, rawImg, opts, allowLocalhost)
			if err != nil {
				return nil, err
			}
			pages = append(pages, page)
		}
		work.Pages = pages
		work.Music = noteMusicWithFallback(work.Music, node.Video, allowLocalhost)
		if len(pages) > 0 && len(pages[0].ImageURLs) > 0 {
			work.CoverURLs = append([]string(nil), pages[0].ImageURLs...)
		} else if node.Video != nil {
			work.CoverURLs = extractCoverURLs(node.Video, allowLocalhost)
		}
		return work, nil
	}

	// Non-note work: check embedded live-room card (aweme_type == 101) before video.
	if node.AwemeType == 101 {
		work.Kind = WorkKindUnsupported
		work.CanonicalURL = "https://www.douyin.com/video/" + id
		if strictUnsupported {
			return nil, &site.Error{
				Site:        site.Douyin,
				Kind:        site.ErrKindBadRequest,
				Unsupported: true,
				Message:     "暂不支持的作品类型（直播卡片），请在浏览器中打开",
			}
		}
		return work, nil
	}

	if node.Video != nil {
		work.CoverURLs = extractCoverURLs(node.Video, allowLocalhost)
		work.DurationSec = normalizeDurationSec(node.Video.Duration, node.Duration)
		work.MediaID = extractVideoURI(node.Video)
		candidates := collectVODStreams(node.Video, opts, allowLocalhost)
		if len(candidates) > 0 {
			work.Kind = WorkKindVideo
			work.CanonicalURL = "https://www.douyin.com/video/" + id
			best := candidates[0]
			if best.DurationSec == 0 {
				best.DurationSec = work.DurationSec
			}
			if work.MediaID == "" {
				work.MediaID = best.URI
			}
			work.Video = &best
			work.AvailableStreams = candidates
			return work, nil
		}
		if uncacheable {
			work.Kind = WorkKindVideo
			work.CanonicalURL = "https://www.douyin.com/video/" + id
			return work, nil
		}
	}

	work.Kind = WorkKindUnsupported
	work.CanonicalURL = "https://www.douyin.com/video/" + id
	if strictUnsupported {
		return nil, &site.Error{
			Site:        site.Douyin,
			Kind:        site.ErrKindBadRequest,
			Unsupported: true,
			Message:     "暂不支持的作品类型，请在浏览器中打开",
		}
	}
	return work, nil
}

func parseNotePage(pageIndex int, img rawNoteImage, opts StreamSelectOptions, allowLocalhost bool) (NotePage, error) {
	imgURLs, imgW, imgH, pageURI := extractNoteImageCandidates(img, allowLocalhost)

	// 1. Live Photo page: live_photo_type == 1 -> MUST carry valid motion clip in img.Video!
	if img.LivePhotoType == 1 {
		if img.Video == nil {
			return NotePage{}, &site.Error{
				Site:    site.Douyin,
				Kind:    site.ErrKindSchemaChanged,
				Message: fmt.Sprintf("实况照片第 %d 页缺少动态视频节点", pageIndex),
			}
		}
		streams := collectVODStreams(img.Video, opts, allowLocalhost)
		if len(streams) == 0 {
			return NotePage{}, &site.Error{
				Site:    site.Douyin,
				Kind:    site.ErrKindSchemaChanged,
				Message: fmt.Sprintf("实况照片第 %d 页缺少无水印动态视频流", pageIndex),
			}
		}
		best := streams[0]
		if len(imgURLs) == 0 {
			imgURLs = extractCoverURLs(img.Video, allowLocalhost)
			imgW, imgH = 0, 0
		}
		return NotePage{
			Index:       pageIndex,
			Kind:        NotePageLivePhoto,
			URI:         firstNonEmpty(pageURI, best.URI),
			Width:       imgW,
			Height:      imgH,
			ImageURLs:   imgURLs,
			VideoStream: &best,
		}, nil
	}

	// 2. Mixed note video page: live_photo_type != 1 with non-empty img.Video playable stream.
	if img.Video != nil {
		streams := collectVODStreams(img.Video, opts, allowLocalhost)
		if len(streams) > 0 {
			best := streams[0]
			if len(imgURLs) == 0 {
				imgURLs = extractCoverURLs(img.Video, allowLocalhost)
				imgW, imgH = 0, 0
			}
			return NotePage{
				Index:       pageIndex,
				Kind:        NotePageVideo,
				URI:         firstNonEmpty(best.URI, pageURI),
				Width:       imgW,
				Height:      imgH,
				ImageURLs:   imgURLs,
				VideoStream: &best,
			}, nil
		}
	}

	if len(imgURLs) == 0 {
		return NotePage{}, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindSchemaChanged,
			Message: fmt.Sprintf("图文作品第 %d 页缺少无水印原图地址", pageIndex),
		}
	}

	// 3. Standard static image vs 4. Unrecognized page subtype fallback (save image + mark unknownKind).
	isKnownStatic := img.LivePhotoType == 0 && (img.ClipType == 0 || img.ClipType == 1 || img.ClipType == 2)
	if !isKnownStatic {
		return NotePage{
			Index:         pageIndex,
			Kind:          NotePageUnknown,
			URI:           pageURI,
			Width:         imgW,
			Height:        imgH,
			ImageURLs:     imgURLs,
			UnknownKind:   true,
			UnknownReason: fmt.Sprintf("未识别图文页子类型(live_photo_type=%d,clip_type=%d)，已保留图片", img.LivePhotoType, img.ClipType),
		}, nil
	}

	return NotePage{
		Index:     pageIndex,
		Kind:      NotePageImage,
		URI:       pageURI,
		Width:     imgW,
		Height:    imgH,
		ImageURLs: imgURLs,
	}, nil
}

// extractNoteImageCandidates gathers watermark-free image URLs across url_list,
// watermark_free_download_url_list, origin_image, bitrate_images, and
// display_image (strictly excluding watermarked download_url_list), ordering
// strictly larger pixel-area sources ahead of smaller ones and applying
// format/ImageX template ranking within each resolution group.
func extractNoteImageCandidates(img rawNoteImage, allowLocalhost bool) ([]string, int, int, string) {
	type imgSource struct {
		urls     []string
		width    int
		height   int
		area     int64
		dataSize int64
		priority int // lower is preferred on equal area + equal URL rank
	}

	var sources []imgSource
	uri := sanitizeMediaURI(img.URI)
	addSource := func(raw []string, w, h int, dataSize int64, rawURI string, priority int) {
		filtered := filterNoteImageURLs(raw, allowLocalhost)
		if len(filtered) == 0 {
			return
		}
		if uri == "" {
			uri = sanitizeMediaURI(rawURI)
		}
		var area int64
		if w > 0 && h > 0 {
			area = int64(w) * int64(h)
		}
		sources = append(sources, imgSource{
			urls:     filtered,
			width:    w,
			height:   h,
			area:     area,
			dataSize: dataSize,
			priority: priority,
		})
	}

	// Watermark-free alternative fields first (download_url_list is NEVER read).
	addSource(img.WatermarkFreeDownloadURLList, img.Width, img.Height, 0, img.URI, 0)
	if img.OriginImage != nil {
		sz, _ := img.OriginImage.DataSize.Int64()
		addSource(
			img.OriginImage.URLList,
			firstPositive(img.OriginImage.Width, img.Width),
			firstPositive(img.OriginImage.Height, img.Height),
			sz,
			img.OriginImage.URI,
			1,
		)
	}
	for _, bi := range img.BitrateImages {
		if bi.BitrateImage != nil {
			sz, _ := bi.BitrateImage.DataSize.Int64()
			addSource(
				bi.BitrateImage.URLList,
				firstPositive(bi.BitrateImage.Width, bi.Width, img.Width),
				firstPositive(bi.BitrateImage.Height, bi.Height, img.Height),
				sz,
				firstNonEmpty(bi.BitrateImage.URI, bi.URI),
				2,
			)
		}
		if len(bi.URLList) > 0 {
			sz, _ := bi.DataSize.Int64()
			addSource(
				bi.URLList,
				firstPositive(bi.Width, img.Width),
				firstPositive(bi.Height, img.Height),
				sz,
				bi.URI,
				2,
			)
		}
	}
	addSource(img.URLList, img.Width, img.Height, 0, img.URI, 3)
	if img.DisplayImage != nil {
		sz, _ := img.DisplayImage.DataSize.Int64()
		addSource(
			img.DisplayImage.URLList,
			firstPositive(img.DisplayImage.Width, img.Width),
			firstPositive(img.DisplayImage.Height, img.Height),
			sz,
			img.DisplayImage.URI,
			4,
		)
	}

	if len(sources) == 0 {
		return nil, img.Width, img.Height, uri
	}

	// When top-level img.Width/Height are absent and higher-priority sources
	// (watermark_free_download_url_list / origin_image / bitrate_images / url_list)
	// carry area == 0 while display_image carries small preview dimensions, never
	// demote the dimension-less higher-priority source behind display_image.
	var maxNonDisplayArea int64
	for _, s := range sources {
		if s.priority < 4 && s.area > maxNonDisplayArea {
			maxNonDisplayArea = s.area
		}
	}
	type rankedSource struct {
		imgSource
		unknownTop bool
		groupArea  int64
	}
	ranked := make([]rankedSource, 0, len(sources))
	for _, s := range sources {
		rs := rankedSource{imgSource: s, groupArea: s.area}
		if s.area == 0 && s.priority < 4 {
			if maxNonDisplayArea > 0 {
				rs.groupArea = maxNonDisplayArea
			} else {
				rs.unknownTop = true
			}
		}
		ranked = append(ranked, rs)
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].unknownTop != ranked[j].unknownTop {
			return ranked[i].unknownTop
		}
		if ranked[i].groupArea != ranked[j].groupArea {
			return ranked[i].groupArea > ranked[j].groupArea
		}
		if ranked[i].dataSize != ranked[j].dataSize {
			return ranked[i].dataSize > ranked[j].dataSize
		}
		return ranked[i].priority < ranked[j].priority
	})

	bestW, bestH := img.Width, img.Height
	if ranked[0].unknownTop {
		bestW, bestH = 0, 0
	} else {
		bestArea := int64(bestW) * int64(bestH)
		for _, rs := range ranked {
			if rs.groupArea != ranked[0].groupArea || rs.unknownTop != ranked[0].unknownTop {
				break
			}
			if rs.area > bestArea {
				bestArea, bestW, bestH = rs.area, rs.width, rs.height
			}
		}
	}

	var out []string
	for i := 0; i < len(ranked); {
		j := i + 1
		for j < len(ranked) && ranked[j].unknownTop == ranked[i].unknownTop && ranked[j].groupArea == ranked[i].groupArea {
			j++
		}
		var group []string
		for k := i; k < j; k++ {
			group = append(group, ranked[k].urls...)
		}
		out = append(out, filterNoteImageURLs(group, allowLocalhost)...)
		i = j
	}
	return dedupStrings(out), bestW, bestH, uri
}

// SelectStreamFromVideoNode selects the best non-watermark progressive MP4 stream per DEC-043.
func SelectStreamFromVideoNode(v *rawVideoNode, opts StreamSelectOptions, allowLocalhost bool) (*SelectedVODStream, error) {
	streams := collectVODStreams(v, opts, allowLocalhost)
	if len(streams) == 0 {
		return nil, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindUnavailable,
			Message: "未找到可用的无水印视频流",
		}
	}
	best := streams[0]
	return &best, nil
}

func collectVODStreams(v *rawVideoNode, opts StreamSelectOptions, allowLocalhost bool) []SelectedVODStream {
	if v == nil || v.EncryptType != 0 {
		return nil
	}

	prefCodec := strings.ToLower(strings.TrimSpace(opts.PreferredCodec))
	if prefCodec != "hevc" && prefCodec != "h265" {
		prefCodec = "avc"
	} else {
		prefCodec = "hevc"
	}

	durSec := normalizeDurationSec(v.Duration, 0)
	needSetToken := v.NeedSetToken || v.IsNeedSetCookie
	baseURI := extractVideoURI(v)
	var out []SelectedVODStream

	for _, br := range v.BitRate {
		// Exclude proprietary ByteVC2 (is_bytevc1 == 2) per DEC-043 & douyin.md §6.5.
		if br.IsBytevc1 == 2 {
			continue
		}
		if br.PlayAddr == nil {
			continue
		}
		urls := filterAndOrderVODURLs(br.PlayAddr.URLList, allowLocalhost)
		if len(urls) == 0 {
			continue
		}

		// Only trust per-stream dimensions from br.PlayAddr itself; never inherit
		// top-level v.Width/v.Height because lower bit_rate[] gears (e.g. normal_720_0)
		// occasionally omit play_addr.width/height and would otherwise inherit 1080x1920.
		var w, h int
		if br.PlayAddr.Width > 0 && br.PlayAddr.Height > 0 {
			w, h = br.PlayAddr.Width, br.PlayAddr.Height
		}
		tier, label := classifyResolutionTier(w, h, br.GearName, br.QualityType)
		codec := classifyVODCodec(br.IsBytevc1, br.IsH265, br.GearName)
		hdr := classifyVODHDR(br.HDRType, br.HDRBit, br.GearName)
		fps := firstPositive(br.FPS, br.FPSLower)
		dataSize, _ := br.PlayAddr.DataSize.Int64()

		out = append(out, SelectedVODStream{
			URI:          firstNonEmpty(baseURI, sanitizeMediaURI(br.PlayAddr.URI)),
			Tier:         tier,
			QualityLabel: label,
			GearName:     br.GearName,
			Codec:        codec,
			HDR:          hdr,
			Width:        w,
			Height:       h,
			FPS:          fps,
			BitRate:      br.BitRate,
			DataSize:     dataSize,
			DurationSec:  durSec,
			NeedSetToken: needSetToken,
			URLs:         urls,
		})
	}

	// Fallback when bit_rate[] is absent (e.g. Live Photo clip or older work).
	if len(out) == 0 {
		appendFallback := func(addr *rawURLContainer, codec string, bytevc1 int) {
			if addr == nil || bytevc1 == 2 {
				return
			}
			urls := filterAndOrderVODURLs(addr.URLList, allowLocalhost)
			if len(urls) == 0 {
				return
			}
			w := firstPositive(addr.Width, v.Width)
			h := firstPositive(addr.Height, v.Height)
			tier, label := classifyResolutionTier(w, h, "", 0)
			sz, _ := addr.DataSize.Int64()
			out = append(out, SelectedVODStream{
				URI:          firstNonEmpty(baseURI, sanitizeMediaURI(addr.URI)),
				Tier:         tier,
				QualityLabel: label,
				Codec:        codec,
				Width:        w,
				Height:       h,
				DataSize:     sz,
				DurationSec:  durSec,
				NeedSetToken: needSetToken,
				URLs:         urls,
			})
		}
		appendFallback(v.PlayAddrH264, "avc", 0)
		appendFallback(v.PlayAddr265, "hevc", 1)
		if len(out) == 0 {
			codec := classifyVODCodec(v.IsBytevc1, 0, "")
			appendFallback(v.PlayAddr, codec, v.IsBytevc1)
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		return CompareVODStreamRank(out[i], out[j], prefCodec, false)
	})

	return out
}

// CompareVODStreamRank reports whether stream a ranks strictly higher than
// stream b under the unified Douyin VOD quality order:
//
//	Tier (highest, or lowest when preferLowestTier)
//	  > PixelArea (exact Width*Height within the same tier)
//	  > DynamicRange (HDR)
//	  > FPS
//	  > PreferredCodec (DEC-043)
//	  > BitRate
//	  > DataSize
func CompareVODStreamRank(a, b SelectedVODStream, prefCodec string, preferLowestTier bool) bool {
	if preferLowestTier {
		if a.Tier != b.Tier {
			if a.Tier > 0 && (b.Tier == 0 || a.Tier < b.Tier) {
				return true
			}
			return false
		}
	} else if a.Tier != b.Tier {
		return a.Tier > b.Tier
	}
	aPixels := streamPixelArea(a.Width, a.Height)
	bPixels := streamPixelArea(b.Width, b.Height)
	if aPixels != bPixels {
		return aPixels > bPixels
	}
	if a.HDR != b.HDR {
		return a.HDR
	}
	if a.FPS != b.FPS {
		return a.FPS > b.FPS
	}
	aPref := strings.EqualFold(a.Codec, prefCodec)
	bPref := strings.EqualFold(b.Codec, prefCodec)
	if aPref != bPref {
		return aPref
	}
	if a.BitRate != b.BitRate {
		return a.BitRate > b.BitRate
	}
	return a.DataSize > b.DataSize
}

func streamPixelArea(w, h int) int64 {
	if w <= 0 || h <= 0 {
		return 0
	}
	return int64(w) * int64(h)
}

func classifyVODHDR(hdrType, hdrBit json.RawMessage, gearName string) bool {
	if parseJSONInt(hdrType) > 0 {
		return true
	}
	if s := strings.ToLower(strings.TrimSpace(rawNumberOrString(hdrType))); s != "" && s != "0" && s != "sdr" && s != "none" {
		return true
	}
	if parseJSONInt(hdrBit) >= 10 {
		return true
	}
	g := strings.ToLower(gearName)
	return strings.Contains(g, "hdr") || strings.Contains(g, "dolby") || strings.Contains(g, "hlg") || strings.Contains(g, "10bit")
}

func classifyVODCodec(isBytevc1, isH265 int, gearName string) string {
	g := strings.ToLower(gearName)
	if isBytevc1 == 1 || isH265 == 1 || strings.Contains(g, "bytevc1") || strings.Contains(g, "bvc1") || strings.Contains(g, "265") || strings.Contains(g, "hevc") {
		return "hevc"
	}
	return "avc"
}

// ClassifyResolutionTier maps video pixel dimensions (with landscape cinema-widescreen
// guards, e.g. 1920x816 -> 1080P) to a normalized resolution tier and label, falling
// back to gearName / qualityType only when pixel dimensions are unavailable.
func ClassifyResolutionTier(width, height int, gearName string, qualityType int) (int, string) {
	return classifyResolutionTier(width, height, gearName, qualityType)
}

func classifyResolutionTier(width, height int, gearName string, qualityType int) (int, string) {
	shortEdge := width
	longEdge := width
	if height > 0 {
		if shortEdge == 0 || height < shortEdge {
			shortEdge = height
		}
		if height > longEdge {
			longEdge = height
		}
	}
	isLandscape := width > 0 && height > 0 && width > height

	// Trust known pixel dimensions FIRST (with a landscape cinema-widescreen
	// long-edge guard, e.g. 1920x816 -> 1080P, 3840x1600 -> 4K) so a 720P
	// stream carrying quality_type == 10 can never be misclassified as 1080P.
	if shortEdge > 0 {
		switch {
		case shortEdge >= 2000 || (isLandscape && longEdge >= 3600 && shortEdge >= 1400):
			return 2160, "4K"
		case shortEdge >= 1350 || (isLandscape && longEdge >= 2500 && shortEdge >= 1000):
			return 1440, "2K"
		case shortEdge >= 960 || (isLandscape && longEdge >= 1800 && shortEdge >= 640):
			return 1080, "1080P"
		case shortEdge >= 680 || (isLandscape && longEdge >= 1200 && shortEdge >= 480):
			return 720, "720P"
		case shortEdge >= 500:
			return 540, "540P"
		case shortEdge >= 400:
			return 480, "480P"
		default:
			return 360, "360P"
		}
	}

	// Only fall back to gear_name / quality_type when pixel dimensions are absent.
	// Prefer explicit resolution tokens in gear_name over quality_type because
	// Douyin endpoints vary quality_type numbering across versions.
	g := strings.ToLower(gearName)
	switch {
	case strings.Contains(g, "2160") || strings.Contains(g, "4k"):
		return 2160, "4K"
	case strings.Contains(g, "1440") || strings.Contains(g, "2k"):
		return 1440, "2K"
	case strings.Contains(g, "1080"):
		return 1080, "1080P"
	case strings.Contains(g, "720"):
		return 720, "720P"
	case strings.Contains(g, "540"):
		return 540, "540P"
	case strings.Contains(g, "480"):
		return 480, "480P"
	case strings.Contains(g, "360"):
		return 360, "360P"
	}
	switch qualityType {
	case 1, 2:
		return 1080, "1080P"
	case 10:
		return 720, "720P"
	case 20:
		return 540, "540P"
	default:
		return 720, "720P"
	}
}

func filterAndOrderVODURLs(raw []string, allowLocalhost bool) []string {
	type scoredURL struct {
		u     string
		score int
	}
	var items []scoredURL
	seen := make(map[string]bool)

	for _, item := range raw {
		uStr := upgradeDouyinHTTPS(item, allowLocalhost)
		if uStr == "" || seen[uStr] {
			continue
		}
		lower := strings.ToLower(uStr)
		// Exclude watermarked playwm or watermark=1 URLs (douyin.md §6.5).
		if strings.Contains(lower, "/playwm/") || strings.Contains(lower, "watermark=1") || strings.Contains(lower, "tplv-dy-water") {
			continue
		}
		parsed, err := url.Parse(uStr)
		if err != nil || parsed.Host == "" {
			continue
		}
		host := strings.ToLower(parsed.Hostname())
		if isEncryptedQuery(parsed) {
			continue
		}

		// Rank direct CDN (douyinvod.com / zjcdn.com non-cold) > cold CDN > other CDN > /aweme/v1/play/ redirector.
		score := 2
		switch {
		case strings.Contains(strings.ToLower(parsed.Path), "/aweme/v1/play"):
			score = 4
		case strings.Contains(host, "-mc-cold"):
			score = 3
		case site.MatchDomainSuffix(host, []string{"douyinvod.com", "zjcdn.com"}) || (allowLocalhost && site.IsLoopbackHost(host)):
			score = 1
		}
		seen[uStr] = true
		items = append(items, scoredURL{u: uStr, score: score})
	}

	sort.SliceStable(items, func(i, j int) bool {
		return items[i].score < items[j].score
	})

	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.u
	}
	return out
}

func filterNoteImageURLs(raw []string, allowLocalhost bool) []string {
	var out []string
	seen := make(map[string]bool, len(raw))

	for _, item := range raw {
		uStr := upgradeDouyinHTTPS(item, allowLocalhost)
		if uStr == "" || seen[uStr] {
			continue
		}
		if site.IsDouyinWatermarkedImageURL(uStr) {
			continue
		}
		parsed, err := url.Parse(uStr)
		if err != nil || parsed.Host == "" {
			continue
		}
		seen[uStr] = true
		out = append(out, uStr)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return site.CompareDouyinImageURLQuality(out[i], out[j]) > 0
	})
	return out
}

func extractCoverURLs(v *rawVideoNode, allowLocalhost bool) []string {
	if v == nil {
		return nil
	}
	var out []string
	for _, box := range []*rawURLContainer{v.OriginCover, v.Cover} {
		if box == nil {
			continue
		}
		out = append(out, filterNoteImageURLs(box.URLList, allowLocalhost)...)
	}
	return dedupStrings(out)
}

func parseMusicNode(m *rawMusicNode, allowLocalhost bool) *MusicInfo {
	if m == nil {
		return nil
	}
	id := strings.TrimSpace(m.IDStr)
	if id == "" {
		id = rawNumberOrString(m.ID)
	}
	var playURLs []string
	appendAudioURL := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		norm := upgradeDouyinHTTPS(trimmed, allowLocalhost)
		if norm == "" {
			return
		}
		if parsed, err := url.Parse(norm); err != nil || parsed.Host == "" {
			return
		}
		playURLs = append(playURLs, norm)
	}
	if m.PlayURL != nil {
		for _, u := range m.PlayURL.URLList {
			appendAudioURL(u)
		}
	}
	if len(playURLs) == 0 {
		if m.PlayURL != nil && looksLikeDirectHTTPURL(m.PlayURL.URI) {
			appendAudioURL(m.PlayURL.URI)
		}
		appendAudioURL(m.OriginalSongURL)
		appendAudioURL(m.OriginalSoundURL)
		for _, u := range extractMusicExtraAudioURLs(m.Extra) {
			appendAudioURL(u)
		}
	}
	playURLs = rankDouyinAudioURLs(playURLs)

	var cover string
	for _, c := range []*rawURLContainer{m.CoverHD, m.CoverLarge, m.CoverMedium} {
		if c != nil {
			list := filterNoteImageURLs(c.URLList, allowLocalhost)
			if len(list) > 0 {
				cover = list[0]
				break
			}
		}
	}
	title := strings.TrimSpace(m.Title)
	author := strings.TrimSpace(m.Author)
	if id == "" && title == "" && len(playURLs) == 0 {
		return nil
	}
	return &MusicInfo{
		ID:              id,
		Title:           title,
		Author:          author,
		DurationSec:     m.Duration,
		IsOriginalSound: m.IsOriginalSound,
		CoverURL:        cover,
		PlayURLs:        playURLs,
	}
}

func looksLikeDirectHTTPURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://")
}

func extractMusicExtraAudioURLs(rawExtra string) []string {
	trimmed := strings.TrimSpace(rawExtra)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &fields); err != nil || len(fields) == 0 {
		return nil
	}
	var out []string
	for _, key := range []string{"original_song_url", "original_sound_url"} {
		rawVal, ok := fields[key]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(rawVal, &s) == nil {
			if looksLikeDirectHTTPURL(s) {
				out = append(out, strings.TrimSpace(s))
			}
			continue
		}
		var list []string
		if json.Unmarshal(rawVal, &list) == nil {
			for _, u := range list {
				if looksLikeDirectHTTPURL(u) {
					out = append(out, strings.TrimSpace(u))
				}
			}
			continue
		}
		var box rawURLContainer
		if json.Unmarshal(rawVal, &box) == nil {
			for _, u := range box.URLList {
				if looksLikeDirectHTTPURL(u) {
					out = append(out, strings.TrimSpace(u))
				}
			}
			if len(box.URLList) == 0 && looksLikeDirectHTTPURL(box.URI) {
				out = append(out, strings.TrimSpace(box.URI))
			}
		}
	}
	return out
}

func douyinAudioFormatRank(rawURL string) int {
	p := strings.ToLower(strings.TrimSpace(rawURL))
	if u, err := url.Parse(p); err == nil && u.Path != "" {
		p = strings.ToLower(u.Path)
	} else {
		p, _, _ = strings.Cut(p, "?")
	}
	switch {
	case strings.HasSuffix(p, ".flac"), strings.HasSuffix(p, ".wav"):
		return 0
	case strings.HasSuffix(p, ".m4a"), strings.HasSuffix(p, ".aac"):
		return 1
	case strings.HasSuffix(p, ".ogg"), strings.HasSuffix(p, ".opus"), strings.HasSuffix(p, ".mp3"):
		return 2
	default:
		return 3
	}
}

func rankDouyinAudioURLs(urls []string) []string {
	deduped := dedupStrings(urls)
	if len(deduped) <= 1 {
		return deduped
	}
	sort.SliceStable(deduped, func(i, j int) bool {
		return douyinAudioFormatRank(deduped[i]) < douyinAudioFormatRank(deduped[j])
	})
	return deduped
}

// noteMusicWithFallback fills a note's music play URLs from the top-level
// video.play_addr when music.play_url has none: on a note that container
// carries the background music audio (§6.4). The download still checks the
// bytes are audio. Without a music node the fallback is not used, so a
// note never gains music the site did not describe.
func noteMusicWithFallback(music *MusicInfo, video *rawVideoNode, allowLocalhost bool) *MusicInfo {
	if music == nil || len(music.PlayURLs) > 0 || video == nil || video.PlayAddr == nil {
		return music
	}
	var urls []string
	for _, u := range video.PlayAddr.URLList {
		if norm := upgradeDouyinHTTPS(u, allowLocalhost); norm != "" {
			urls = append(urls, norm)
		}
	}
	if len(urls) == 0 && looksLikeDirectHTTPURL(video.PlayAddr.URI) {
		if norm := upgradeDouyinHTTPS(video.PlayAddr.URI, allowLocalhost); norm != "" {
			urls = append(urls, norm)
		}
	}
	if len(urls) == 0 {
		return music
	}
	out := *music
	out.PlayURLs = rankDouyinAudioURLs(urls)
	return &out
}

var (
	reVideoURI = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)
	reMediaSeg = regexp.MustCompile(`^[A-Za-z0-9_-]{2,128}$`)
)

func extractVideoURI(v *rawVideoNode) string {
	if v == nil {
		return ""
	}
	for _, box := range []*rawURLContainer{v.PlayAddr, v.PlayAddrH264, v.PlayAddr265} {
		if box != nil {
			if tok := sanitizeMediaURI(box.URI); tok != "" {
				return tok
			}
		}
	}
	for _, br := range v.BitRate {
		if br.PlayAddr != nil {
			if tok := sanitizeMediaURI(br.PlayAddr.URI); tok != "" {
				return tok
			}
		}
	}
	return ""
}

// sanitizeMediaURI normalizes a Douyin video_id or TOS image object URI into a
// clean, URL-free, slash-free media identifier token (or "" when unsafe).
func sanitizeMediaURI(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 160 {
		return ""
	}
	if strings.Contains(s, "://") || strings.Contains(s, "..") || strings.ContainsAny(s, "?#&=\\ \t\r\n\"'<>:") {
		return ""
	}
	lower := strings.ToLower(s)
	for _, bad := range []string{".com", ".cn", ".net", ".org", ".tv", "douyinvod", "byteimg", "zjcdn", "sessionid", "cookie", "token"} {
		if strings.Contains(lower, bad) {
			return ""
		}
	}
	if !strings.Contains(s, "/") {
		if reMediaSeg.MatchString(s) {
			return s
		}
		return ""
	}
	parts := strings.Split(s, "/")
	if len(parts) > 4 {
		return ""
	}
	cleanParts := make([]string, 0, len(parts))
	for _, p := range parts {
		if !reMediaSeg.MatchString(p) {
			return ""
		}
		cleanParts = append(cleanParts, p)
	}
	joined := strings.Join(cleanParts, "_")
	if len(joined) > 160 {
		return cleanParts[len(cleanParts)-1]
	}
	return joined
}

// originalSourceURLs builds the play redirector URL for the untranscoded source
// (原画): ratio=default with watermark=0. It is the same public, watermark-free
// play endpoint the web player falls back to; it carries no Cookie and no
// signature. Empty when the redirector is disabled or no usable video URI is
// available across play_addr / play_addr_h264 / play_addr_265 / bit_rate[].
func originalSourceURLs(playOriginal string, v *rawVideoNode) []string {
	playOriginal = strings.TrimSpace(playOriginal)
	if playOriginal == "" || v == nil {
		return nil
	}
	uri := extractOriginalVideoURI(v)
	if uri == "" {
		return nil
	}
	q := url.Values{}
	q.Set("video_id", uri)
	q.Set("ratio", "default")
	q.Set("improve_bitrate", "1")
	q.Set("watermark", "0")
	q.Set("line", "0")
	return []string{playOriginal + "?" + q.Encode()}
}

func extractOriginalVideoURI(v *rawVideoNode) string {
	if v == nil {
		return ""
	}
	for _, box := range []*rawURLContainer{v.PlayAddr, v.PlayAddrH264, v.PlayAddr265} {
		if box != nil {
			if uri := strings.TrimSpace(box.URI); reVideoURI.MatchString(uri) {
				return uri
			}
		}
	}
	for _, br := range v.BitRate {
		if br.PlayAddr != nil {
			if uri := strings.TrimSpace(br.PlayAddr.URI); reVideoURI.MatchString(uri) {
				return uri
			}
		}
	}
	if tok := extractVideoURI(v); reVideoURI.MatchString(tok) {
		return tok
	}
	return ""
}

func detectPaidOrEncrypted(node *rawAwemeNode) (bool, string) {
	if node == nil {
		return false, ""
	}
	if node.ChargeInfo != nil && node.ChargeInfo.IsChargeContent && !node.ChargeInfo.HasPaid {
		return true, "该作品为付费内容且当前账号未购买，不支持缓存"
	}
	if node.Video != nil {
		if node.Video.EncryptType != 0 {
			return true, "该作品视频流已加密，不支持缓存"
		}
		if node.Video.PlayAddr != nil {
			for _, u := range node.Video.PlayAddr.URLList {
				if parsed, err := url.Parse(u); err == nil && isEncryptedQuery(parsed) {
					return true, "该作品视频流已加密，不支持缓存"
				}
			}
		}
		for _, br := range node.Video.BitRate {
			if br.PlayAddr == nil {
				continue
			}
			for _, u := range br.PlayAddr.URLList {
				if parsed, err := url.Parse(u); err == nil && isEncryptedQuery(parsed) {
					return true, "该作品视频流已加密，不支持缓存"
				}
			}
		}
	}
	return false, ""
}

func isEncryptedQuery(u *url.URL) bool {
	if u == nil {
		return false
	}
	q := u.Query()
	return q.Get("drm_type") != "" || q.Get("encryption") == "1" || strings.Contains(strings.ToLower(u.RawQuery), "cenc")
}

func toAuthorSummary(a *rawDouyinAuthor, allowLocalhost bool) AuthorSummary {
	if a == nil {
		return AuthorSummary{}
	}
	uniqueID := strings.TrimSpace(a.UniqueID)
	shortID := strings.TrimSpace(a.ShortID)
	if uniqueID == "" && shortID != "" && shortID != "0" {
		uniqueID = shortID
	}
	return AuthorSummary{
		SecUID:    strings.TrimSpace(a.SecUID),
		UID:       strings.TrimSpace(a.uidString()),
		UniqueID:  uniqueID,
		ShortID:   shortID,
		Nickname:  strings.TrimSpace(a.Nickname),
		Signature: strings.TrimSpace(a.Signature),
		AvatarURL: pickAuthorAvatar(a, allowLocalhost),
		RoomID:    a.roomIDString(),
		WebRID:    a.embeddedWebRID(),
	}
}

func pickAuthorAvatar(a *rawDouyinAuthor, allowLocalhost bool) string {
	if a == nil {
		return ""
	}
	for _, box := range []*rawURLContainer{a.AvatarLarger, a.AvatarMedium, a.AvatarThumb} {
		if box == nil {
			continue
		}
		urls := filterNoteImageURLs(box.URLList, allowLocalhost)
		if len(urls) > 0 {
			return urls[0]
		}
	}
	return ""
}

func deriveWorkTitle(desc, fallbackID string) string {
	for _, line := range strings.Split(desc, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			if utf8.RuneCountInString(trimmed) > 80 {
				runes := []rune(trimmed)
				return string(runes[:80]) + "…"
			}
			return trimmed
		}
	}
	if fallbackID != "" {
		return "抖音作品 " + fallbackID
	}
	return "抖音作品"
}

func normalizeDurationSec(videoMs, outerMs int64) int {
	v := videoMs
	if v <= 0 {
		v = outerMs
	}
	if v <= 0 {
		return 0
	}
	sec := int((v + 500) / 1000)
	if sec < 1 {
		return 1
	}
	return sec
}

func rawNumberOrString(raw json.RawMessage) string {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(t, &s) == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(t))
	dec.UseNumber()
	if dec.Decode(&n) == nil {
		return strings.TrimSpace(n.String())
	}
	return ""
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func dedupStrings(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
