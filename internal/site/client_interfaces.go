package site

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"time"
)

// IsNilClient reports whether an interface value is nil or holds a typed-nil
// pointer, preventing typed-nil concrete site clients (e.g. (*bilibili.Client)(nil))
// from bypassing nil guards inside core managers.
func IsNilClient(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

// AuthStateProvider reports and enforces login state for a site client.
type AuthStateProvider interface {
	HasAuth() bool
	RequireAuth(endpoint string) error
}

// AutomaticErrorReporter reports background/automatic stop errors back to a site client.
type AutomaticErrorReporter interface {
	ReportAutomaticError(ctx context.Context, err error)
}

// PlayURLProvider probes playable video/audio stream options for a cached video part.
type PlayURLProvider interface {
	PlayURL(ctx context.Context, bvid string, cid int64, opts PlaySelectionOptions) (PlayPlan, error)
}

// AuthorInfo holds basic creator metadata (and optional role Title for collaboration staff).
type AuthorInfo struct {
	Mid   int64  `json:"mid"`
	Name  string `json:"name"`
	Face  string `json:"face"`
	Title string `json:"title,omitempty"`
}

// VideoStaffMember aliases AuthorInfo for collaboration members.
type VideoStaffMember = AuthorInfo

// VideoPage describes a single P (part) of a multi-part video.
type VideoPage struct {
	CID      int64  `json:"cid"`
	Page     int    `json:"page"`
	Title    string `json:"title"`
	Duration int    `json:"duration"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
}

// VideoStat holds interaction counters for a video.
type VideoStat struct {
	View     int64 `json:"view"`
	Danmaku  int64 `json:"danmaku"`
	Reply    int64 `json:"reply"`
	Favorite int64 `json:"favorite"`
	Coin     int64 `json:"coin"`
	Share    int64 `json:"share"`
	Like     int64 `json:"like"`
}

// VideoDetail holds metadata and part list for a multi-part video.
type VideoDetail struct {
	BVID              string             `json:"bvid"`
	AID               int64              `json:"aid"`
	Title             string             `json:"title"`
	Desc              string             `json:"desc"`
	Links             []TextLink         `json:"links,omitempty"`
	Cover             string             `json:"cover"`
	PubTs             int64              `json:"pubTs"`
	Duration          int                `json:"duration"`
	TName             string             `json:"tname,omitempty"`
	Stat              VideoStat          `json:"stat"`
	Author            AuthorInfo         `json:"author"`
	Staff             []VideoStaffMember `json:"staff,omitempty"`
	Pages             []VideoPage        `json:"pages"`
	IsUpowerExclusive bool               `json:"isUpowerExclusive,omitempty"`
	IsUpowerPlay      bool               `json:"isUpowerPlay,omitempty"`
	IsUpowerPreview   bool               `json:"isUpowerPreview,omitempty"`
	CanonicalURL      string             `json:"canonicalUrl"`
}

// IsUpowerLocked reports whether this video is charging-exclusive and the signed-in account lacks full playback access.
func (d VideoDetail) IsUpowerLocked() bool {
	return d.IsUpowerExclusive && !d.IsUpowerPlay
}

// IsUpowerUnlocked reports whether this video is charging-exclusive and unlocked for the signed-in account.
func (d VideoDetail) IsUpowerUnlocked() bool {
	return d.IsUpowerExclusive && d.IsUpowerPlay
}

// HasStaffMember reports whether mid is the uploader or a collaboration member.
func (d VideoDetail) HasStaffMember(mid int64) bool {
	if mid <= 0 {
		return false
	}
	if d.Author.Mid == mid {
		return true
	}
	for _, m := range d.Staff {
		if m.Mid == mid {
			return true
		}
	}
	return false
}

// StaffMember returns the collaboration member with mid, if any.
func (d VideoDetail) StaffMember(mid int64) (AuthorInfo, bool) {
	for _, m := range d.Staff {
		if m.Mid == mid {
			return m, true
		}
	}
	return AuthorInfo{}, false
}

// DynamicMedia describes an image (and optional live-photo clip) attached to a dynamic post.
type DynamicMedia struct {
	URL     string  `json:"url"`
	Width   int     `json:"width,omitempty"`
	Height  int     `json:"height,omitempty"`
	SizeKB  float64 `json:"sizeKb,omitempty"`
	LiveURL string  `json:"liveUrl,omitempty"`
}

// DynamicVideoRef describes a video referenced inside a dynamic post.
type DynamicVideoRef struct {
	BVID         string `json:"bvid"`
	AID          int64  `json:"aid,omitempty"`
	Title        string `json:"title"`
	Cover        string `json:"cover"`
	Desc         string `json:"desc,omitempty"`
	DurationText string `json:"durationText,omitempty"`
	DurationSec  int    `json:"durationSec,omitempty"`
}

// DynamicLiveInfo describes live room metadata embedded in a live dynamic post.
type DynamicLiveInfo struct {
	RoomID         int64  `json:"roomId,omitempty"`
	Title          string `json:"title,omitempty"`
	Cover          string `json:"cover,omitempty"`
	AreaName       string `json:"areaName,omitempty"`
	ParentAreaName string `json:"parentAreaName,omitempty"`
	WatchedText    string `json:"watchedText,omitempty"`
	BadgeText      string `json:"badgeText,omitempty"`
	LiveStatus     int    `json:"liveStatus,omitempty"` // 0 = offline, 1 = live, 2 = round
	LiveStartTime  int64  `json:"liveStartTime,omitempty"`
	URL            string `json:"url,omitempty"`
}

// DynamicItem represents a parsed dynamic post.
type DynamicItem struct {
	ID           string            `json:"id"`
	Type         string            `json:"type"`
	TypeLabel    string            `json:"typeLabel"`
	Author       AuthorInfo        `json:"author"`
	PubTs        int64             `json:"pubTs"`
	PubAction    string            `json:"pubAction,omitempty"`
	Title        string            `json:"title"`
	Text         string            `json:"text"`
	Links        []TextLink        `json:"links,omitempty"`
	Card         *RichCardSummary  `json:"card,omitempty"`
	Live         *DynamicLiveInfo  `json:"live,omitempty"`
	Images       []DynamicMedia    `json:"images,omitempty"`
	Videos       []DynamicVideoRef `json:"videos,omitempty"`
	Origin       *DynamicItem      `json:"origin,omitempty"`
	Pinned       bool              `json:"pinned,omitempty"`
	IsOnlyFans   bool              `json:"isOnlyFans,omitempty"`
	Blocked      bool              `json:"blocked,omitempty"`
	BlockedHint  string            `json:"blockedHint,omitempty"`
	Degraded     bool              `json:"degraded,omitempty"`
	CanonicalURL string            `json:"canonicalUrl"`
}

// UserDynamicsPage represents a page of creator space dynamics.
type UserDynamicsPage struct {
	HasMore bool          `json:"hasMore"`
	Offset  string        `json:"offset"`
	Items   []DynamicItem `json:"items"`
}

// UserVideoItem represents an item in a creator's uploaded videos list.
type UserVideoItem struct {
	BVID         string `json:"bvid"`
	AID          int64  `json:"aid"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	Cover        string `json:"cover"`
	Length       string `json:"length"`
	DurationSec  int    `json:"durationSec"`
	PubTs        int64  `json:"pubTs"`
	PlayCount    int    `json:"playCount"`
	CommentCount int    `json:"commentCount"`
	Mid          int64  `json:"mid"`
	Author       string `json:"author"`
}

// UserVideoZone describes one partition bucket in a creator's video listing.
type UserVideoZone struct {
	TID   int    `json:"tid"`
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// UserVideosPage holds a paginated slice of creator videos.
type UserVideosPage struct {
	Page     int             `json:"page"`
	PageSize int             `json:"pageSize"`
	Total    int             `json:"total"`
	Items    []UserVideoItem `json:"items"`
	Zones    []UserVideoZone `json:"zones,omitempty"`
}

// FollowingUser describes a creator in the signed-in user's Bilibili following list.
type FollowingUser struct {
	Mid     int64  `json:"mid"`
	Uname   string `json:"uname"`
	Face    string `json:"face"`
	Sign    string `json:"sign"`
	Special int    `json:"special,omitempty"`
}

// DanmakuOptions configures optional metadata for fetching danmaku segments.
type DanmakuOptions struct {
	BVID string // optional video BVID used for Referer header
	AID  int64  // optional aid passed as pid query parameter
}

// SubtitleTrack holds a downloaded and converted CC subtitle track.
type SubtitleTrack struct {
	Lan         string `json:"lan"`
	LanDoc      string `json:"lanDoc"`
	SubtitleURL string `json:"-"`
	AI          bool   `json:"ai,omitempty"`
	ErrorKind   string `json:"errorKind,omitempty"`
	VTT         []byte `json:"-"`
	SRT         []byte `json:"-"`
}

// VideoChapter holds one chapter marker (看点) for a video part.
type VideoChapter struct {
	FromSec int    `json:"fromSec"`
	ToSec   int    `json:"toSec"`
	Title   string `json:"title"`
}

// PlayerPartExtras holds subtitles and chapter markers returned for a video part.
type PlayerPartExtras struct {
	Subtitles []SubtitleTrack `json:"subtitles,omitempty"`
	Chapters  []VideoChapter  `json:"chapters,omitempty"`
}

// LiveRoomInit holds canonical room information resolved for a live room.
type LiveRoomInit struct {
	RoomID     int64 `json:"roomId"`
	ShortID    int64 `json:"shortId"`
	UID        int64 `json:"uid"`
	LiveStatus int   `json:"liveStatus"` // 0=offline, 1=live, 2=carousel
	Encrypted  bool  `json:"encrypted"`
	Locked     bool  `json:"locked"`
	LiveTime   int64 `json:"liveTime"`
}

// LiveUserStatus holds live broadcast status for a single numeric UID.
type LiveUserStatus struct {
	UID        int64  `json:"uid"`
	RoomID     int64  `json:"roomId"`
	ShortID    int64  `json:"shortId"`
	Title      string `json:"title"`
	Uname      string `json:"uname"`
	Face       string `json:"face"`
	Cover      string `json:"cover"`
	AreaName   string `json:"areaName"`
	LiveStatus int    `json:"liveStatus"` // 0=offline, 1=live, 2=carousel
	LiveTime   int64  `json:"liveTime"`
	Online     int    `json:"online"`
}

// LivePlaySelection holds the chosen live stream protocol, format, codec, quality, and ordered URLs.
type LivePlaySelection struct {
	RoomID      int64    `json:"roomId"`
	UID         int64    `json:"uid"`
	LiveStatus  int      `json:"liveStatus"`
	LiveTime    int64    `json:"liveTime,omitempty"`
	Protocol    string   `json:"protocol"` // "http_hls" or "http_stream"
	Format      string   `json:"format"`   // "fmp4", "ts", "flv"
	Codec       string   `json:"codec"`    // "avc", "hevc", "av1"
	Quality     int      `json:"quality"`
	QualityName string   `json:"qualityName"`
	URLs        []string `json:"-"`
}

// CreatorFeedClient provides paginated creator videos and dynamics for incremental subscription checks.
type CreatorFeedClient interface {
	AuthStateProvider
	UserVideos(ctx context.Context, mid int64, pn, ps int, order, keyword string, tid ...int) (UserVideosPage, error)
	UserDynamics(ctx context.Context, hostMid int64, offset string) (UserDynamicsPage, error)
}

// LiveStreamClient provides batch live status, room init, play stream selection,
// cover fetching, and live media HTTP transport for live recording.
type LiveStreamClient interface {
	AuthStateProvider
	AutomaticErrorReporter
	AllowLocalhost() bool
	RoomInit(ctx context.Context, roomOrShortID int64) (LiveRoomInit, error)
	LiveStatusByUIDs(ctx context.Context, uids []int64) (map[int64]LiveUserStatus, error)
	LiveRoomPlayInfo(ctx context.Context, roomID int64, codecOrder []string) (LivePlaySelection, error)
	FetchImage(ctx context.Context, rawURL string) ([]byte, error)
	ValidateLiveMediaURL(rawURL string, allowScheduled bool) error
	LiveMediaHTTPClient() (*http.Client, time.Duration)
	WrapMediaReader(rc io.ReadCloser) io.ReadCloser
}

// VideoDownloadClient provides video/dynamic metadata, DASH stream planning,
// danmaku/subtitle extras, and media HTTP transport for the download manager.
type VideoDownloadClient interface {
	AuthStateProvider
	AutomaticErrorReporter
	PlayURLProvider
	AllowLocalhost() bool
	VideoDetail(ctx context.Context, bvidOrAid string) (VideoDetail, error)
	DynamicDetail(ctx context.Context, dynID string) (DynamicItem, error)
	DanmakuXMLWithOptions(ctx context.Context, cid int64, durationSec int, opts DanmakuOptions) ([]byte, error)
	MissingSubtitlesAndChapters(ctx context.Context, bvid string, cid int64, includeAI bool, savedLanguages []string, fetchSubtitleBodies ...bool) (PlayerPartExtras, error)
	MediaHTTPClient() (*http.Client, time.Duration)
	ValidateMediaURL(rawURL string) error
	WrapMediaReader(rc io.ReadCloser) io.ReadCloser
}
