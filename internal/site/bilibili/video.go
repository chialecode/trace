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
const UpowerLockedMessage = site.UpowerLockedMessage

// NewUpowerLockedError constructs a structured ErrKindForbidden error before playurl is requested.
func NewUpowerLockedError(endpoint string) *SiteError {
	return site.NewUpowerLockedError(endpoint)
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

// AuthorInfo aliases site.AuthorInfo.
type AuthorInfo = site.AuthorInfo

// VideoStaffMember aliases site.VideoStaffMember.
type VideoStaffMember = site.VideoStaffMember

// VideoPage aliases site.VideoPage.
type VideoPage = site.VideoPage

// VideoStat aliases site.VideoStat.
type VideoStat = site.VideoStat

// VideoDetail aliases site.VideoDetail.
type VideoDetail = site.VideoDetail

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
			Site:     site.Bilibili,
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
	return site.NormalizeBilibiliImageURL(raw)
}

// HasImageProcessingSuffix reports whether rawURL carries a Bilibili CDN
// image processing suffix (e.g. @100w_100h.webp, @...avif, @...jpg) in its path.
func HasImageProcessingSuffix(rawURL string) bool {
	return site.HasBilibiliImageProcessingSuffix(rawURL)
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
