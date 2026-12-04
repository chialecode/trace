package bilibili

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/chialecode/trace/internal/site"
)

var reVideoDetailBVID = regexp.MustCompile(`^(?i)BV1[0-9A-Za-z]{1,20}$`)

// UpowerLockedMessage explains why an unpurchased charging-exclusive video cannot be cached.
const UpowerLockedMessage = "充电专属：当前登录账号未开通该 UP 主充电权益，暂不支持缓存"

// NewUpowerLockedError constructs a structured ErrKindForbidden error before playurl is requested.
func NewUpowerLockedError(endpoint string) *SiteError {
	return &SiteError{
		Site:     site.Bilibili,
		Kind:     ErrKindForbidden,
		Endpoint: site.SanitizeEndpoint(endpoint),
		Message:  UpowerLockedMessage,
	}
}

type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	switch string(trimmed) {
	case "true", "1", `"true"`, `"1"`:
		*b = true
	case "false", "0", "null", `"false"`, `"0"`, `""`:
		*b = false
	default:
		*b = false
	}
	return nil
}

// AuthorInfo holds basic creator metadata (and optional role Title for collaboration staff).
type AuthorInfo struct {
	Mid   int64  `json:"mid"`
	Name  string `json:"name"`
	Face  string `json:"face"`
	Title string `json:"title,omitempty"`
}

// VideoStaffMember aliases AuthorInfo for collaboration members parsed from data.staff[].
type VideoStaffMember = AuthorInfo

// VideoPage describes a single P (part) of a Bilibili video.
type VideoPage struct {
	CID      int64  `json:"cid"`
	Page     int    `json:"page"`
	Title    string `json:"title"`
	Duration int    `json:"duration"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
}

// VideoStat holds interaction counters for a Bilibili video.
type VideoStat struct {
	View     int64 `json:"view"`
	Danmaku  int64 `json:"danmaku"`
	Reply    int64 `json:"reply"`
	Favorite int64 `json:"favorite"`
	Coin     int64 `json:"coin"`
	Share    int64 `json:"share"`
	Like     int64 `json:"like"`
}

// VideoDetail holds metadata and part list for a Bilibili video.
type VideoDetail struct {
	BVID              string             `json:"bvid"`
	AID               int64              `json:"aid"`
	Title             string             `json:"title"`
	Desc              string             `json:"desc"`
	Links             []site.TextLink    `json:"links,omitempty"`
	Cover             string             `json:"cover"`
	PubTs             int64              `json:"pubTs"`
	Duration          int                `json:"duration"`
	TName             string             `json:"tname,omitempty"`
	Stat              VideoStat          `json:"stat"`
	Author            AuthorInfo         `json:"author"`
	Staff             []VideoStaffMember `json:"staff,omitempty"` // collaboration members (联合投稿), uploader included; empty for single-author videos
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

// VideoDetail fetches video details from /x/web-interface/wbi/view.
func (c *Client) VideoDetail(ctx context.Context, bvidOrAid string) (VideoDetail, error) {
	params := url.Values{}
	trimmed := strings.TrimSpace(bvidOrAid)
	switch {
	case reVideoDetailBVID.MatchString(trimmed):
		params.Set("bvid", normalizeBVID(trimmed))
	case strings.HasPrefix(strings.ToLower(trimmed), "av"):
		aid := strings.TrimPrefix(strings.ToLower(trimmed), "av")
		if !rePureNum.MatchString(aid) {
			return VideoDetail{}, &SiteError{
				Site:     site.Bilibili,
				Kind:     ErrKindBadRequest,
				Endpoint: "/x/web-interface/wbi/view",
				Message:  "无效的哔哩哔哩视频编号",
			}
		}
		params.Set("aid", aid)
	case rePureNum.MatchString(trimmed):
		params.Set("aid", trimmed)
	default:
		return VideoDetail{}, &SiteError{
			Site:     site.Bilibili,
			Kind:     ErrKindBadRequest,
			Endpoint: "/x/web-interface/wbi/view",
			Message:  "无效的哔哩哔哩视频编号",
		}
	}

	if err := c.RequireAuth("/x/web-interface/wbi/view"); err != nil {
		return VideoDetail{}, err
	}

	var raw struct {
		BVID     string           `json:"bvid"`
		AID      int64            `json:"aid"`
		Title    string           `json:"title"`
		Desc     string           `json:"desc"`
		DescV2   []rawVideoDescV2 `json:"desc_v2"`
		Pic      string           `json:"pic"`
		PubDate  int64            `json:"pubdate"`
		Duration int              `json:"duration"`
		TName    string           `json:"tname"`
		CID      int64            `json:"cid"`
		Stat     struct {
			View     int64 `json:"view"`
			Danmaku  int64 `json:"danmaku"`
			Reply    int64 `json:"reply"`
			Favorite int64 `json:"favorite"`
			Coin     int64 `json:"coin"`
			Share    int64 `json:"share"`
			Like     int64 `json:"like"`
		} `json:"stat"`
		Dimension struct {
			Width  int `json:"width"`
			Height int `json:"height"`
		} `json:"dimension"`
		Owner struct {
			Mid  int64  `json:"mid"`
			Name string `json:"name"`
			Face string `json:"face"`
		} `json:"owner"`
		Staff []rawVideoStaff `json:"staff"`
		Pages []struct {
			CID       int64  `json:"cid"`
			Page      int    `json:"page"`
			Part      string `json:"part"`
			Duration  int    `json:"duration"`
			Dimension struct {
				Width  int `json:"width"`
				Height int `json:"height"`
			} `json:"dimension"`
		} `json:"pages"`
		IsUpowerExclusive flexBool `json:"is_upower_exclusive"`
		IsUpowerPlay      flexBool `json:"is_upower_play"`
		IsUpowerPreview   flexBool `json:"is_upower_preview"`
	}

	if err := c.doWBIGetWithReferer(ctx, "/x/web-interface/wbi/view", params, &raw, c.videoReferer(params.Get("bvid"))); err != nil {
		return VideoDetail{}, err
	}
	if raw.BVID == "" && raw.AID > 0 {
		raw.BVID = AvToBv(raw.AID)
	}
	if raw.BVID == "" {
		return VideoDetail{}, &SiteError{
			Kind:     ErrKindSchemaChanged,
			Endpoint: "/x/web-interface/wbi/view",
			Message:  "视频详情响应缺少 bvid",
		}
	}

	pages := make([]VideoPage, 0, max(1, len(raw.Pages)))
	for _, p := range raw.Pages {
		partTitle := strings.TrimSpace(p.Part)
		if partTitle == "" {
			partTitle = raw.Title
		}
		pages = append(pages, VideoPage{
			CID:      p.CID,
			Page:     p.Page,
			Title:    partTitle,
			Duration: p.Duration,
			Width:    p.Dimension.Width,
			Height:   p.Dimension.Height,
		})
	}
	if len(pages) == 0 && raw.CID > 0 {
		pages = append(pages, VideoPage{
			CID:      raw.CID,
			Page:     1,
			Title:    raw.Title,
			Duration: raw.Duration,
			Width:    raw.Dimension.Width,
			Height:   raw.Dimension.Height,
		})
	}

	descText := raw.Desc
	if strings.TrimSpace(descText) == "" && len(raw.DescV2) > 0 {
		descText = buildDescFromDescV2(raw.DescV2)
	}
	descLinks := extractVideoDescV2Links(descText, raw.DescV2)

	return VideoDetail{
		BVID:     raw.BVID,
		AID:      raw.AID,
		Title:    raw.Title,
		Desc:     descText,
		Links:    descLinks,
		Cover:    NormalizeImageURL(raw.Pic),
		PubTs:    raw.PubDate,
		Duration: raw.Duration,
		TName:    raw.TName,
		Stat: VideoStat{
			View:     raw.Stat.View,
			Danmaku:  raw.Stat.Danmaku,
			Reply:    raw.Stat.Reply,
			Favorite: raw.Stat.Favorite,
			Coin:     raw.Stat.Coin,
			Share:    raw.Stat.Share,
			Like:     raw.Stat.Like,
		},
		Author: AuthorInfo{
			Mid:  raw.Owner.Mid,
			Name: raw.Owner.Name,
			Face: NormalizeImageURL(raw.Owner.Face),
		},
		Staff:             staffInfos(raw.Staff),
		Pages:             pages,
		IsUpowerExclusive: bool(raw.IsUpowerExclusive),
		IsUpowerPlay:      bool(raw.IsUpowerPlay),
		IsUpowerPreview:   bool(raw.IsUpowerPreview),
		CanonicalURL:      fmt.Sprintf("https://www.bilibili.com/video/%s", raw.BVID),
	}, nil
}

type rawVideoDescV2 struct {
	RawText string          `json:"raw_text"`
	Type    int             `json:"type"`
	BizID   json.RawMessage `json:"biz_id"`
}

func buildDescFromDescV2(nodes []rawVideoDescV2) string {
	var sb strings.Builder
	for _, n := range nodes {
		if n.Type == 2 {
			name := strings.TrimSpace(n.RawText)
			if name == "" {
				continue
			}
			if !strings.HasPrefix(name, "@") && !strings.HasPrefix(name, "＠") {
				sb.WriteByte('@')
			}
			sb.WriteString(name)
			continue
		}
		sb.WriteString(n.RawText)
	}
	return strings.TrimSpace(sb.String())
}

func extractVideoDescV2Links(desc string, nodes []rawVideoDescV2) []site.TextLink {
	if len(nodes) == 0 {
		return nil
	}
	var links []site.TextLink
	seen := make(map[string]bool)
	for _, n := range nodes {
		if n.Type != 2 {
			continue
		}
		bizID := rawDynamicIDString(n.BizID)
		if !rePureNum.MatchString(bizID) {
			continue
		}
		name := cleanBilibiliLinkLabel(n.RawText)
		if name == "" {
			continue
		}
		atLabel := name
		if !strings.HasPrefix(atLabel, "@") && !strings.HasPrefix(atLabel, "＠") {
			atLabel = "@" + atLabel
		}
		label := atLabel
		if desc != "" && !strings.Contains(desc, atLabel) && strings.Contains(desc, name) {
			label = name
		}
		links = appendUniqueBilibiliLink(links, seen, label, "https://space.bilibili.com/"+bizID)
	}
	return links
}

type rawVideoStaff struct {
	Mid   int64  `json:"mid"`
	Title string `json:"title"`
	Name  string `json:"name"`
	Face  string `json:"face"`
}

func staffInfos(raw []rawVideoStaff) []VideoStaffMember {
	var out []VideoStaffMember
	for _, m := range raw {
		if m.Mid <= 0 {
			continue
		}
		out = append(out, VideoStaffMember{
			Mid:   m.Mid,
			Name:  m.Name,
			Face:  NormalizeImageURL(m.Face),
			Title: strings.TrimSpace(m.Title),
		})
	}
	return out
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

func normalizeHTTPSURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "//") {
		return "https:" + raw
	}
	if strings.HasPrefix(raw, "http://") && !strings.Contains(raw, "127.0.0.1") && !strings.Contains(raw, "localhost") {
		return "https://" + strings.TrimPrefix(raw, "http://")
	}
	return raw
}

// NormalizeImageURL upgrades scheme to HTTPS (keeping local test endpoints on http)
// and strips Bilibili CDN processing suffixes such as @100w_100h.webp / @...avif / @...jpg
// from the URL path so downloads always request the original image asset.
func NormalizeImageURL(raw string) string {
	norm := normalizeHTTPSURL(raw)
	if norm == "" {
		return ""
	}
	u, err := url.Parse(norm)
	if err != nil || u.Path == "" {
		return norm
	}
	lastSlash := strings.LastIndexByte(u.Path, '/')
	seg := u.Path[lastSlash+1:]
	if at := strings.IndexByte(seg, '@'); at > 0 {
		u.Path = u.Path[:lastSlash+1+at]
		u.RawPath = ""
		return u.String()
	}
	return norm
}

// HasImageProcessingSuffix reports whether rawURL carries a Bilibili CDN
// image processing suffix (e.g. @100w_100h.webp, @...avif, @...jpg) in its path.
func HasImageProcessingSuffix(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err == nil && u.Path != "" {
		lastSlash := strings.LastIndexByte(u.Path, '/')
		seg := u.Path[lastSlash+1:]
		return strings.IndexByte(seg, '@') > 0
	}
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	lastSlash := strings.LastIndexByte(trimmed, '/')
	return strings.IndexByte(trimmed[lastSlash+1:], '@') > 0
}

func parseDurationText(length string) int {
	parts := strings.Split(strings.TrimSpace(length), ":")
	total := 0
	for _, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil {
			return 0
		}
		total = total*60 + v
	}
	return total
}
