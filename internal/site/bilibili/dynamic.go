package bilibili

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/chialecode/trace/internal/site"
)

// DynamicMedia describes an image attached to a dynamic post.
type DynamicMedia struct {
	URL    string  `json:"url"`
	Width  int     `json:"width,omitempty"`
	Height int     `json:"height,omitempty"`
	SizeKB float64 `json:"sizeKb,omitempty"`
	// LiveURL is the motion clip of a live photo (实况); the image is its
	// still frame.
	LiveURL string `json:"liveUrl,omitempty"`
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

// DynamicLiveInfo describes live room metadata embedded in a
// DYNAMIC_TYPE_LIVE_RCMD or DYNAMIC_TYPE_LIVE dynamic.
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

// DynamicItem represents a parsed Bilibili dynamic post.
type DynamicItem struct {
	ID           string                `json:"id"`
	Type         string                `json:"type"`
	TypeLabel    string                `json:"typeLabel"`
	Author       AuthorInfo            `json:"author"`
	PubTs        int64                 `json:"pubTs"`
	PubAction    string                `json:"pubAction,omitempty"`
	Title        string                `json:"title"`
	Text         string                `json:"text"`
	Links        []site.TextLink       `json:"links,omitempty"`
	Card         *site.RichCardSummary `json:"card,omitempty"`
	Live         *DynamicLiveInfo      `json:"live,omitempty"`
	Images       []DynamicMedia        `json:"images,omitempty"`
	Videos       []DynamicVideoRef     `json:"videos,omitempty"`
	Origin       *DynamicItem          `json:"origin,omitempty"`
	Pinned       bool                  `json:"pinned,omitempty"`
	IsOnlyFans   bool                  `json:"isOnlyFans,omitempty"`
	Blocked      bool                  `json:"blocked,omitempty"`
	BlockedHint  string                `json:"blockedHint,omitempty"`
	Degraded     bool                  `json:"degraded,omitempty"`
	CanonicalURL string                `json:"canonicalUrl"`
}

// UserDynamicsPage represents a page of user space dynamics.
type UserDynamicsPage struct {
	HasMore bool          `json:"hasMore"`
	Offset  string        `json:"offset"`
	Items   []DynamicItem `json:"items"`
}

// UserDynamics fetches a page of user dynamics from /x/polymer/web-dynamic/v1/feed/space.
func (c *Client) UserDynamics(ctx context.Context, hostMid int64, offset string) (UserDynamicsPage, error) {
	if err := c.RequireAuth("/x/polymer/web-dynamic/v1/feed/space"); err != nil {
		return UserDynamicsPage{}, err
	}
	if hostMid <= 0 {
		return UserDynamicsPage{}, &SiteError{
			Kind:    ErrKindBadRequest,
			Message: "无效的用户 UID",
		}
	}

	params := url.Values{}
	params.Set("host_mid", strconv.FormatInt(hostMid, 10))
	params.Set("offset", offset)
	params.Set("timezone_offset", "-480")
	params.Set("features", "itemOpusStyle,listOnlyfans,opusBigCover,onlyfansVote,onlyfansAssetsV2")

	var raw struct {
		HasMore bool              `json:"has_more"`
		Offset  string            `json:"offset"`
		Items   []rawDynamicEntry `json:"items"`
	}
	if err := c.doWBIGetWithReferer(ctx, "/x/polymer/web-dynamic/v1/feed/space", params, &raw, c.spaceReferer(hostMid)); err != nil {
		return UserDynamicsPage{}, err
	}

	items := make([]DynamicItem, 0, len(raw.Items))
	for _, entry := range raw.Items {
		parsed := parseDynamicEntry(entry)
		if parsed.ID != "" {
			items = append(items, parsed)
		}
	}
	return UserDynamicsPage{
		HasMore: raw.HasMore,
		Offset:  raw.Offset,
		Items:   items,
	}, nil
}

// DynamicDetail fetches a single dynamic post from /x/polymer/web-dynamic/v1/detail.
func (c *Client) DynamicDetail(ctx context.Context, dynID string) (DynamicItem, error) {
	if err := c.RequireAuth("/x/polymer/web-dynamic/v1/detail"); err != nil {
		return DynamicItem{}, err
	}
	dynID = strings.TrimSpace(dynID)
	if dynID == "" {
		return DynamicItem{}, &SiteError{
			Kind:    ErrKindBadRequest,
			Message: "动态 ID 不能为空",
		}
	}

	q := url.Values{}
	q.Set("id", dynID)
	q.Set("timezone_offset", "-480")
	q.Set("features", "itemOpusStyle,listOnlyfans,opusBigCover,onlyfansVote,onlyfansAssetsV2")
	fullURL := strings.TrimRight(c.endpoints.APIBase, "/") + "/x/polymer/web-dynamic/v1/detail?" + q.Encode()

	var raw struct {
		Item rawDynamicEntry `json:"item"`
	}
	if _, err := c.doBiliJSONWithOptions(ctx, http.MethodGet, fullURL, nil, "", true, &raw, true, apiRequestOptions{referer: "https://t.bilibili.com/" + dynID}); err != nil {
		return DynamicItem{}, err
	}
	item := parseDynamicEntry(raw.Item)
	if item.ID == "" {
		return DynamicItem{}, &SiteError{
			Kind:     ErrKindSchemaChanged,
			Endpoint: site.SanitizeEndpoint(fullURL),
			Message:  "动态详情响应缺少 id_str",
		}
	}
	return item, nil
}

type rawDynamicRichTextNode struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	OrigText string          `json:"orig_text"`
	RID      json.RawMessage `json:"rid"`
	JumpURL  string          `json:"jump_url"`
	Pics     []struct {
		Src     string  `json:"src"`
		URL     string  `json:"url"`
		Width   int     `json:"width"`
		Height  int     `json:"height"`
		Size    float64 `json:"size"`
		LiveURL string  `json:"live_url"`
	} `json:"pics"`
}

type rawDynamicAdditional struct {
	Type   string `json:"type"`
	Common *struct {
		HeadText string `json:"head_text"`
		Title    string `json:"title"`
		Desc1    string `json:"desc1"`
		Desc2    string `json:"desc2"`
		JumpURL  string `json:"jump_url"`
	} `json:"common"`
	UGC *struct {
		HeadText   string `json:"head_text"`
		Title      string `json:"title"`
		DescSecond string `json:"desc_second"`
		JumpURL    string `json:"jump_url"`
		IDStr      string `json:"id_str"`
	} `json:"ugc"`
	Vote *struct {
		Desc    string          `json:"desc"`
		JumpURL string          `json:"jump_url"`
		VoteID  json.RawMessage `json:"vote_id"`
	} `json:"vote"`
	Reserve *struct {
		Title string `json:"title"`
		Desc1 *struct {
			Text string `json:"text"`
		} `json:"desc1"`
		JumpURL string `json:"jump_url"`
	} `json:"reserve"`
	Goods *struct {
		HeadText string `json:"head_text"`
		Items    []struct {
			Name    string `json:"name"`
			JumpURL string `json:"jump_url"`
		} `json:"items"`
	} `json:"goods"`
	Match *struct {
		HeadText string `json:"head_text"`
		JumpURL  string `json:"jump_url"`
	} `json:"match"`
}

type rawDynamicEntry struct {
	IDStr  string          `json:"id_str"`
	Type   string          `json:"type"`
	Origin json.RawMessage `json:"orig"`
	Basic  *struct {
		IsOnlyFans flexBool `json:"is_only_fans"`
	} `json:"basic"`
	Modules struct {
		ModuleTag *struct {
			Text string `json:"text"`
		} `json:"module_tag"`
		ModuleAuthor struct {
			Mid       int64       `json:"mid"`
			Name      string      `json:"name"`
			Face      string      `json:"face"`
			PubTs     json.Number `json:"pub_ts"`
			PubAction string      `json:"pub_action"`
		} `json:"module_author"`
		ModuleDynamic struct {
			Topic *struct {
				ID      json.RawMessage `json:"id"`
				Name    string          `json:"name"`
				JumpURL string          `json:"jump_url"`
			} `json:"topic"`
			Desc *struct {
				Text          string                   `json:"text"`
				RichTextNodes []rawDynamicRichTextNode `json:"rich_text_nodes"`
			} `json:"desc"`
			Major *struct {
				Type string `json:"type"`
				Opus *struct {
					Title   string `json:"title"`
					JumpURL string `json:"jump_url"`
					Summary struct {
						Text          string                   `json:"text"`
						RichTextNodes []rawDynamicRichTextNode `json:"rich_text_nodes"`
					} `json:"summary"`
					Pics []struct {
						URL     string  `json:"url"`
						Width   int     `json:"width"`
						Height  int     `json:"height"`
						Size    float64 `json:"size"`
						LiveURL string  `json:"live_url"`
					} `json:"pics"`
				} `json:"opus"`
				Draw *struct {
					Items []struct {
						Src     string  `json:"src"`
						Width   int     `json:"width"`
						Height  int     `json:"height"`
						Size    float64 `json:"size"`
						LiveURL string  `json:"live_url"`
					} `json:"items"`
				} `json:"draw"`
				Archive *struct {
					AID          json.Number `json:"aid"`
					BVID         string      `json:"bvid"`
					Title        string      `json:"title"`
					Cover        string      `json:"cover"`
					Desc         string      `json:"desc"`
					DurationText string      `json:"duration_text"`
				} `json:"archive"`
				UGCSeason *struct {
					AID          json.Number `json:"aid"`
					BVID         string      `json:"bvid"`
					Title        string      `json:"title"`
					Cover        string      `json:"cover"`
					Desc         string      `json:"desc"`
					DurationText string      `json:"duration_text"`
					JumpURL      string      `json:"jump_url"`
				} `json:"ugc_season"`
				Article *struct {
					ID      int64    `json:"id"`
					Title   string   `json:"title"`
					Desc    string   `json:"desc"`
					Covers  []string `json:"covers"`
					JumpURL string   `json:"jump_url"`
				} `json:"article"`
				Common *struct {
					Title   string `json:"title"`
					Desc    string `json:"desc"`
					Cover   string `json:"cover"`
					JumpURL string `json:"jump_url"`
					Badge   *struct {
						Text string `json:"text"`
					} `json:"badge"`
				} `json:"common"`
				Music *struct {
					ID      json.Number `json:"id"`
					Title   string      `json:"title"`
					Label   string      `json:"label"`
					Cover   string      `json:"cover"`
					JumpURL string      `json:"jump_url"`
				} `json:"music"`
				PGC *struct {
					Title    string      `json:"title"`
					Cover    string      `json:"cover"`
					JumpURL  string      `json:"jump_url"`
					Epid     json.Number `json:"epid"`
					SeasonID json.Number `json:"season_id"`
				} `json:"pgc"`
				Courses *struct {
					ID      json.Number `json:"id"`
					Title   string      `json:"title"`
					Desc    string      `json:"desc"`
					Cover   string      `json:"cover"`
					JumpURL string      `json:"jump_url"`
				} `json:"courses"`
				Live *struct {
					ID         any    `json:"id"`
					Title      string `json:"title"`
					Cover      string `json:"cover"`
					JumpURL    string `json:"jump_url"`
					DescFirst  string `json:"desc_first"`
					DescSecond string `json:"desc_second"`
					LiveState  any    `json:"live_state"`
					Badge      *struct {
						Text string `json:"text"`
					} `json:"badge"`
				} `json:"live"`
				LiveRcmd *struct {
					Content string `json:"content"`
				} `json:"live_rcmd"`
				Blocked *struct {
					HintMessage string `json:"hint_message"`
				} `json:"blocked"`
			} `json:"major"`
			Additional *rawDynamicAdditional `json:"additional"`
		} `json:"module_dynamic"`
	} `json:"modules"`
}

func appendDynamicImageDedup(images []DynamicMedia, media DynamicMedia) []DynamicMedia {
	media.URL = NormalizeImageURL(media.URL)
	if media.URL == "" {
		return images
	}
	media.LiveURL = normalizeHTTPSURL(media.LiveURL)
	for i := range images {
		if images[i].URL == media.URL {
			if images[i].LiveURL == "" && media.LiveURL != "" {
				images[i].LiveURL = media.LiveURL
			}
			if images[i].Width == 0 && media.Width > 0 {
				images[i].Width = media.Width
			}
			if images[i].Height == 0 && media.Height > 0 {
				images[i].Height = media.Height
			}
			if images[i].SizeKB == 0 && media.SizeKB > 0 {
				images[i].SizeKB = media.SizeKB
			}
			return images
		}
	}
	return append(images, media)
}

func appendRichTextNodePics(images []DynamicMedia, nodes []rawDynamicRichTextNode) []DynamicMedia {
	for _, node := range nodes {
		for _, pic := range node.Pics {
			rawURL := strings.TrimSpace(pic.Src)
			if rawURL == "" {
				rawURL = strings.TrimSpace(pic.URL)
			}
			if rawURL == "" {
				continue
			}
			images = appendDynamicImageDedup(images, DynamicMedia{
				URL:     rawURL,
				Width:   pic.Width,
				Height:  pic.Height,
				SizeKB:  pic.Size,
				LiveURL: pic.LiveURL,
			})
		}
	}
	return images
}

func resolveUGCSeasonBVID(bvid string, aid int64, jumpURL string) (string, int64) {
	if trimmed := strings.TrimSpace(bvid); trimmed != "" {
		if m := reBV.FindStringSubmatch(trimmed); len(m) == 2 {
			return normalizeBVID(m[1]), aid
		}
		if strings.HasPrefix(strings.ToLower(trimmed), "bv1") {
			return normalizeBVID(trimmed), aid
		}
	}
	if m := reBV.FindStringSubmatch(jumpURL); len(m) == 2 {
		return normalizeBVID(m[1]), aid
	}
	if aid <= 0 {
		if m := reAV.FindStringSubmatch(jumpURL); len(m) == 2 {
			if parsed, err := strconv.ParseInt(m[1], 10, 64); err == nil && parsed > 0 {
				aid = parsed
			}
		}
	}
	if aid > 0 {
		return AvToBv(aid), aid
	}
	return "", aid
}

func resolveBilibiliMajorJumpURL(rawJump string, fallback func() string) string {
	if strings.TrimSpace(rawJump) != "" {
		return normalizeBilibiliSafeWebURL(rawJump)
	}
	if fallback != nil {
		return normalizeBilibiliSafeWebURL(fallback())
	}
	return ""
}

func joinBiliLiveMeta(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		dup := false
		for _, existing := range out {
			if existing == trimmed {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, trimmed)
		}
	}
	return strings.Join(out, " · ")
}

func bilibiliLiveBadgeLabel(badgeText string, liveStatus int) string {
	if trimmed := strings.TrimSpace(badgeText); trimmed != "" {
		return trimmed
	}
	switch liveStatus {
	case 1:
		return "直播中"
	case 2:
		return "轮播中"
	default:
		return "直播"
	}
}

func extractBiliLiveRoomIDFromURL(rawURL string) int64 {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Hostname(), "live.bilibili.com") {
		return 0
	}
	seg := strings.Trim(u.Path, "/")
	if strings.HasPrefix(strings.ToLower(seg), "h5/") {
		seg = strings.TrimPrefix(seg[3:], "/")
	}
	if idx := strings.IndexByte(seg, '/'); idx >= 0 {
		seg = seg[:idx]
	}
	if !rePureNum.MatchString(seg) {
		return 0
	}
	id, err := strconv.ParseInt(seg, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

func appendRichTextNodeLinks(links []site.TextLink, seen map[string]bool, nodes []rawDynamicRichTextNode) []site.TextLink {
	for _, node := range nodes {
		typ := strings.ToUpper(strings.TrimSpace(node.Type))
		rid := rawDynamicIDString(node.RID)
		rawJump := strings.TrimSpace(node.JumpURL)
		lbl := cleanBilibiliLinkLabel(firstNonEmptyBili(node.Text, node.OrigText))

		switch typ {
		case "RICH_TEXT_NODE_TYPE_AT":
			if !rePureNum.MatchString(rid) || lbl == "" {
				continue
			}
			links = appendUniqueBilibiliLink(links, seen, lbl, "https://space.bilibili.com/"+rid)

		case "RICH_TEXT_NODE_TYPE_WEB":
			target := ""
			if rawJump != "" {
				target = normalizeBilibiliSafeWebURL(rawJump)
			} else if orig := strings.TrimSpace(node.OrigText); orig != "" {
				target = normalizeBilibiliSafeWebURL(orig)
			}
			if target == "" {
				continue
			}
			links = appendUniqueBilibiliLink(links, seen, lbl, target)

		case "RICH_TEXT_NODE_TYPE_BV":
			target := resolveBilibiliMajorJumpURL(rawJump, func() string {
				if m := reBV.FindStringSubmatch(rid); len(m) == 2 {
					return "https://www.bilibili.com/video/" + normalizeBVID(m[1])
				}
				if strings.HasPrefix(strings.ToLower(rid), "bv1") {
					return "https://www.bilibili.com/video/" + normalizeBVID(rid)
				}
				if rePureNum.MatchString(rid) {
					return "https://www.bilibili.com/video/av" + rid
				}
				return ""
			})
			if target == "" {
				continue
			}
			if lbl == "" {
				lbl = rid
			}
			links = appendUniqueBilibiliLink(links, seen, lbl, target)

		case "RICH_TEXT_NODE_TYPE_AV":
			target := resolveBilibiliMajorJumpURL(rawJump, func() string {
				if rePureNum.MatchString(rid) {
					return "https://www.bilibili.com/video/av" + rid
				}
				return ""
			})
			if target == "" {
				continue
			}
			links = appendUniqueBilibiliLink(links, seen, lbl, target)

		case "RICH_TEXT_NODE_TYPE_CV":
			target := resolveBilibiliMajorJumpURL(rawJump, func() string {
				if rePureNum.MatchString(rid) {
					return "https://www.bilibili.com/read/cv" + rid
				}
				return ""
			})
			if target == "" {
				continue
			}
			links = appendUniqueBilibiliLink(links, seen, lbl, target)

		case "RICH_TEXT_NODE_TYPE_TOPIC",
			"RICH_TEXT_NODE_TYPE_VOTE",
			"RICH_TEXT_NODE_TYPE_OGV_SEASON",
			"RICH_TEXT_NODE_TYPE_LOTTERY",
			"RICH_TEXT_NODE_TYPE_GOODS":
			target := normalizeBilibiliSafeWebURL(rawJump)
			if target == "" {
				continue
			}
			links = appendUniqueBilibiliLink(links, seen, lbl, target)
		}
	}
	return links
}

func parseDynamicEntry(raw rawDynamicEntry) DynamicItem {
	pubTs, _ := raw.Modules.ModuleAuthor.PubTs.Int64()
	item := DynamicItem{
		ID:   raw.IDStr,
		Type: raw.Type,
		Author: AuthorInfo{
			Mid:  raw.Modules.ModuleAuthor.Mid,
			Name: raw.Modules.ModuleAuthor.Name,
			Face: NormalizeImageURL(raw.Modules.ModuleAuthor.Face),
		},
		PubTs:        pubTs,
		PubAction:    strings.TrimSpace(raw.Modules.ModuleAuthor.PubAction),
		Pinned:       raw.Modules.ModuleTag != nil && strings.Contains(raw.Modules.ModuleTag.Text, "置顶"),
		IsOnlyFans:   raw.Basic != nil && bool(raw.Basic.IsOnlyFans),
		CanonicalURL: fmt.Sprintf("https://t.bilibili.com/%s", raw.IDStr),
	}

	seenLinks := make(map[string]bool)
	setCard := func(kind, label, title, desc, rawURL string) {
		cleanURL := normalizeBilibiliSafeWebURL(rawURL)
		cleanTitle := strings.TrimSpace(title)
		cleanDesc := strings.TrimSpace(desc)
		cleanLabel := strings.TrimSpace(label)
		if cleanURL != "" {
			linkLbl := firstNonEmptyBili(cleanTitle, cleanLabel)
			item.Links = appendUniqueBilibiliLink(item.Links, seenLinks, linkLbl, cleanURL)
		}
		if item.Card == nil && (cleanURL != "" || cleanTitle != "") {
			item.Card = &site.RichCardSummary{
				Kind:  kind,
				Label: cleanLabel,
				Title: cleanTitle,
				Desc:  cleanDesc,
				URL:   cleanURL,
			}
		}
	}

	if raw.Modules.ModuleDynamic.Desc != nil {
		item.Text = strings.TrimSpace(raw.Modules.ModuleDynamic.Desc.Text)
		if len(raw.Modules.ModuleDynamic.Desc.RichTextNodes) > 0 {
			item.Links = appendRichTextNodeLinks(item.Links, seenLinks, raw.Modules.ModuleDynamic.Desc.RichTextNodes)
		}
	}

	major := raw.Modules.ModuleDynamic.Major
	if major != nil {
		if major.Opus != nil {
			if major.Opus.Title != "" {
				item.Title = strings.TrimSpace(major.Opus.Title)
			}
			if item.Text == "" && major.Opus.Summary.Text != "" {
				item.Text = strings.TrimSpace(major.Opus.Summary.Text)
			}
			if len(major.Opus.Summary.RichTextNodes) > 0 {
				item.Links = appendRichTextNodeLinks(item.Links, seenLinks, major.Opus.Summary.RichTextNodes)
			}
			for _, p := range major.Opus.Pics {
				if p.URL != "" {
					item.Images = appendDynamicImageDedup(item.Images, DynamicMedia{
						URL:     p.URL,
						Width:   p.Width,
						Height:  p.Height,
						SizeKB:  p.Size,
						LiveURL: p.LiveURL,
					})
				}
			}
		}
		if major.Draw != nil && len(item.Images) == 0 {
			for _, d := range major.Draw.Items {
				if d.Src != "" {
					item.Images = appendDynamicImageDedup(item.Images, DynamicMedia{
						URL:     d.Src,
						Width:   d.Width,
						Height:  d.Height,
						SizeKB:  d.Size,
						LiveURL: d.LiveURL,
					})
				}
			}
		}
		if major.Archive != nil && major.Archive.BVID != "" {
			aid, _ := major.Archive.AID.Int64()
			if item.Title == "" {
				item.Title = major.Archive.Title
			}
			item.Videos = append(item.Videos, DynamicVideoRef{
				BVID:         major.Archive.BVID,
				AID:          aid,
				Title:        major.Archive.Title,
				Cover:        NormalizeImageURL(major.Archive.Cover),
				Desc:         major.Archive.Desc,
				DurationText: major.Archive.DurationText,
				DurationSec:  parseDurationText(major.Archive.DurationText),
			})
		}
		if major.UGCSeason != nil {
			aid, _ := major.UGCSeason.AID.Int64()
			bvid, resolvedAID := resolveUGCSeasonBVID(major.UGCSeason.BVID, aid, major.UGCSeason.JumpURL)
			if item.Title == "" {
				item.Title = strings.TrimSpace(major.UGCSeason.Title)
			}
			if item.Text == "" {
				item.Text = strings.TrimSpace(major.UGCSeason.Desc)
			}
			coverURL := NormalizeImageURL(major.UGCSeason.Cover)
			if coverURL != "" {
				item.Images = appendDynamicImageDedup(item.Images, DynamicMedia{URL: coverURL})
			}
			if bvid != "" {
				item.Videos = append(item.Videos, DynamicVideoRef{
					BVID:         bvid,
					AID:          resolvedAID,
					Title:        major.UGCSeason.Title,
					Cover:        coverURL,
					Desc:         major.UGCSeason.Desc,
					DurationText: major.UGCSeason.DurationText,
					DurationSec:  parseDurationText(major.UGCSeason.DurationText),
				})
			} else if seasonURL := normalizeBilibiliSafeWebURL(major.UGCSeason.JumpURL); seasonURL != "" {
				setCard("webpage", "合集", major.UGCSeason.Title, major.UGCSeason.Desc, seasonURL)
			}
		}
		if major.Article != nil {
			if item.Title == "" {
				item.Title = major.Article.Title
			}
			if item.Text == "" {
				item.Text = major.Article.Desc
			}
			for _, cov := range major.Article.Covers {
				if cov != "" {
					item.Images = appendDynamicImageDedup(item.Images, DynamicMedia{URL: cov})
				}
			}
			artURL := resolveBilibiliMajorJumpURL(major.Article.JumpURL, func() string {
				if major.Article.ID > 0 {
					return fmt.Sprintf("https://www.bilibili.com/read/cv%d", major.Article.ID)
				}
				return ""
			})
			setCard("article", "专栏", major.Article.Title, major.Article.Desc, artURL)
		}
		if major.Common != nil {
			if item.Title == "" {
				item.Title = strings.TrimSpace(major.Common.Title)
			}
			if item.Text == "" {
				item.Text = strings.TrimSpace(major.Common.Desc)
			}
			if major.Common.Cover != "" {
				item.Images = appendDynamicImageDedup(item.Images, DynamicMedia{URL: major.Common.Cover})
			}
			badgeText := ""
			if major.Common.Badge != nil {
				badgeText = strings.TrimSpace(major.Common.Badge.Text)
			}
			setCard("webpage", firstNonEmptyBili(badgeText, "网页链接"), major.Common.Title, major.Common.Desc, major.Common.JumpURL)
		}
		if major.Music != nil {
			if item.Title == "" {
				item.Title = strings.TrimSpace(major.Music.Title)
			}
			if item.Text == "" {
				item.Text = strings.TrimSpace(major.Music.Label)
			}
			if major.Music.Cover != "" {
				item.Images = appendDynamicImageDedup(item.Images, DynamicMedia{URL: major.Music.Cover})
			}
			musicID, _ := major.Music.ID.Int64()
			musicURL := resolveBilibiliMajorJumpURL(major.Music.JumpURL, func() string {
				if musicID > 0 {
					return fmt.Sprintf("https://www.bilibili.com/audio/au%d", musicID)
				}
				return ""
			})
			setCard("music", "音频", major.Music.Title, major.Music.Label, musicURL)
		}
		if major.PGC != nil {
			if item.Title == "" {
				item.Title = strings.TrimSpace(major.PGC.Title)
			}
			if major.PGC.Cover != "" {
				item.Images = appendDynamicImageDedup(item.Images, DynamicMedia{URL: major.PGC.Cover})
			}
			epid, _ := major.PGC.Epid.Int64()
			seasonID, _ := major.PGC.SeasonID.Int64()
			pgcURL := resolveBilibiliMajorJumpURL(major.PGC.JumpURL, func() string {
				if epid > 0 {
					return fmt.Sprintf("https://www.bilibili.com/bangumi/play/ep%d", epid)
				}
				if seasonID > 0 {
					return fmt.Sprintf("https://www.bilibili.com/bangumi/play/ss%d", seasonID)
				}
				return ""
			})
			setCard("webpage", "番剧/影视", major.PGC.Title, "", pgcURL)
		}
		if major.Courses != nil {
			if item.Title == "" {
				item.Title = strings.TrimSpace(major.Courses.Title)
			}
			if item.Text == "" {
				item.Text = strings.TrimSpace(major.Courses.Desc)
			}
			if major.Courses.Cover != "" {
				item.Images = appendDynamicImageDedup(item.Images, DynamicMedia{URL: major.Courses.Cover})
			}
			courseID, _ := major.Courses.ID.Int64()
			courseURL := resolveBilibiliMajorJumpURL(major.Courses.JumpURL, func() string {
				if courseID > 0 {
					return fmt.Sprintf("https://www.bilibili.com/cheese/play/ss%d", courseID)
				}
				return ""
			})
			setCard("webpage", "课程", major.Courses.Title, major.Courses.Desc, courseURL)
		}
		if major.Live != nil {
			liveTitle := strings.TrimSpace(major.Live.Title)
			liveCover := NormalizeImageURL(major.Live.Cover)
			if item.Title == "" {
				item.Title = liveTitle
			}
			if liveCover != "" {
				item.Images = appendDynamicImageDedup(item.Images, DynamicMedia{URL: liveCover})
			}
			roomID, _ := parseJSONInt64(major.Live.ID)
			if roomID < 0 {
				roomID = 0
			}
			liveURL := resolveBilibiliMajorJumpURL(major.Live.JumpURL, func() string {
				if roomID > 0 {
					return fmt.Sprintf("https://live.bilibili.com/%d", roomID)
				}
				return ""
			})
			if roomID <= 0 && liveURL != "" {
				roomID = extractBiliLiveRoomIDFromURL(liveURL)
			}
			areaName := strings.TrimSpace(major.Live.DescFirst)
			watchedText := strings.TrimSpace(major.Live.DescSecond)
			liveState, _ := parseJSONInt(major.Live.LiveState)
			badgeText := ""
			if major.Live.Badge != nil {
				badgeText = strings.TrimSpace(major.Live.Badge.Text)
			}
			cardDesc := joinBiliLiveMeta(areaName, watchedText)
			cardLabel := bilibiliLiveBadgeLabel(badgeText, liveState)
			if roomID > 0 || liveTitle != "" || liveCover != "" || liveURL != "" || cardDesc != "" {
				item.Live = &DynamicLiveInfo{
					RoomID:      roomID,
					Title:       liveTitle,
					Cover:       liveCover,
					AreaName:    areaName,
					WatchedText: watchedText,
					BadgeText:   badgeText,
					LiveStatus:  liveState,
					URL:         liveURL,
				}
			}
			setCard("live", cardLabel, liveTitle, cardDesc, liveURL)
		}
		if major.LiveRcmd != nil && strings.TrimSpace(major.LiveRcmd.Content) != "" {
			var rcmd struct {
				LivePlayInfo struct {
					RoomID         any    `json:"room_id"`
					Title          string `json:"title"`
					Cover          string `json:"cover"`
					Link           string `json:"link"`
					AreaName       string `json:"area_name"`
					ParentAreaName string `json:"parent_area_name"`
					LiveStatus     any    `json:"live_status"`
					LiveStartTime  any    `json:"live_start_time"`
					WatchedShow    *struct {
						TextLarge string `json:"text_large"`
						TextSmall string `json:"text_small"`
						Num       any    `json:"num"`
					} `json:"watched_show"`
				} `json:"live_play_info"`
			}
			dec := json.NewDecoder(strings.NewReader(major.LiveRcmd.Content))
			dec.UseNumber()
			if err := dec.Decode(&rcmd); err == nil {
				info := rcmd.LivePlayInfo
				liveTitle := strings.TrimSpace(info.Title)
				liveCover := NormalizeImageURL(info.Cover)
				if item.Title == "" {
					item.Title = liveTitle
				}
				if liveCover != "" {
					item.Images = appendDynamicImageDedup(item.Images, DynamicMedia{URL: liveCover})
				}
				roomID, _ := parseJSONInt64(info.RoomID)
				if roomID < 0 {
					roomID = 0
				}
				liveURL := resolveBilibiliMajorJumpURL(info.Link, func() string {
					if roomID > 0 {
						return fmt.Sprintf("https://live.bilibili.com/%d", roomID)
					}
					return ""
				})
				if roomID <= 0 && liveURL != "" {
					roomID = extractBiliLiveRoomIDFromURL(liveURL)
				}
				areaName := strings.TrimSpace(info.AreaName)
				parentAreaName := strings.TrimSpace(info.ParentAreaName)
				displayArea := firstNonEmptyBili(areaName, parentAreaName)
				watchedText := ""
				if info.WatchedShow != nil {
					watchedText = firstNonEmptyBili(info.WatchedShow.TextLarge, info.WatchedShow.TextSmall)
					if watchedText == "" {
						if n, nOK := parseJSONInt64(info.WatchedShow.Num); nOK && n > 0 {
							watchedText = fmt.Sprintf("%d人看过", n)
						}
					}
				}
				liveStatus, _ := parseJSONInt(info.LiveStatus)
				liveStartTime, _ := parseJSONInt64(info.LiveStartTime)
				if liveStartTime < 0 {
					liveStartTime = 0
				}
				cardDesc := joinBiliLiveMeta(displayArea, watchedText)
				cardLabel := bilibiliLiveBadgeLabel("", liveStatus)
				if roomID > 0 || liveTitle != "" || liveCover != "" || liveURL != "" || cardDesc != "" {
					item.Live = &DynamicLiveInfo{
						RoomID:         roomID,
						Title:          liveTitle,
						Cover:          liveCover,
						AreaName:       displayArea,
						ParentAreaName: parentAreaName,
						WatchedText:    watchedText,
						LiveStatus:     liveStatus,
						LiveStartTime:  liveStartTime,
						URL:            liveURL,
					}
				}
				setCard("live", cardLabel, liveTitle, cardDesc, liveURL)
			}
		}
		if major.Opus != nil && len(major.Opus.Summary.RichTextNodes) > 0 {
			item.Images = appendRichTextNodePics(item.Images, major.Opus.Summary.RichTextNodes)
		}
		if major.Blocked != nil || strings.EqualFold(strings.TrimSpace(major.Type), "MAJOR_TYPE_BLOCKED") {
			item.Blocked = true
			if major.Blocked != nil {
				item.BlockedHint = strings.TrimSpace(major.Blocked.HintMessage)
			}
			if item.BlockedHint == "" {
				item.BlockedHint = "充电专属内容，当前登录账号未开通该 UP 主充电权益"
			}
		}
	}
	if raw.Modules.ModuleDynamic.Desc != nil && len(raw.Modules.ModuleDynamic.Desc.RichTextNodes) > 0 {
		item.Images = appendRichTextNodePics(item.Images, raw.Modules.ModuleDynamic.Desc.RichTextNodes)
	}

	if topic := raw.Modules.ModuleDynamic.Topic; topic != nil {
		topicURL := resolveBilibiliMajorJumpURL(topic.JumpURL, func() string {
			if tid := rawDynamicIDString(topic.ID); rePureNum.MatchString(tid) {
				return "https://www.bilibili.com/v/topic/detail/?topic_id=" + tid
			}
			return ""
		})
		if topicURL != "" {
			topicLabel := cleanBilibiliLinkLabel(topic.Name)
			if topicLabel != "" && (!strings.HasPrefix(topicLabel, "#") || !strings.HasSuffix(topicLabel, "#")) {
				core := strings.TrimSpace(strings.Trim(topicLabel, "#"))
				if core != "" {
					topicLabel = "#" + core + "#"
				}
			}
			item.Links = appendUniqueBilibiliLink(item.Links, seenLinks, firstNonEmptyBili(topicLabel, "话题"), topicURL)
		}
	}

	if add := raw.Modules.ModuleDynamic.Additional; add != nil {
		if add.Common != nil {
			setCard("webpage", firstNonEmptyBili(add.Common.HeadText, "相关链接"), add.Common.Title, firstNonEmptyBili(add.Common.Desc1, add.Common.Desc2), add.Common.JumpURL)
		}
		if add.UGC != nil {
			ugcURL := resolveBilibiliMajorJumpURL(add.UGC.JumpURL, func() string {
				if m := reBV.FindStringSubmatch(add.UGC.IDStr); len(m) == 2 {
					return "https://www.bilibili.com/video/" + normalizeBVID(m[1])
				}
				if rePureNum.MatchString(strings.TrimSpace(add.UGC.IDStr)) {
					return "https://www.bilibili.com/video/av" + strings.TrimSpace(add.UGC.IDStr)
				}
				return ""
			})
			setCard("webpage", firstNonEmptyBili(add.UGC.HeadText, "相关视频"), add.UGC.Title, add.UGC.DescSecond, ugcURL)
		}
		if add.Vote != nil {
			setCard("vote", "投票", add.Vote.Desc, "", add.Vote.JumpURL)
		}
		if add.Reserve != nil {
			desc := ""
			if add.Reserve.Desc1 != nil {
				desc = add.Reserve.Desc1.Text
			}
			setCard("webpage", "预约", add.Reserve.Title, desc, add.Reserve.JumpURL)
		}
		if add.Goods != nil {
			head := firstNonEmptyBili(add.Goods.HeadText, "相关商品")
			for _, g := range add.Goods.Items {
				gURL := normalizeBilibiliSafeWebURL(g.JumpURL)
				if gURL == "" {
					continue
				}
				if item.Card == nil {
					setCard("webpage", head, g.Name, "", gURL)
				} else {
					item.Links = appendUniqueBilibiliLink(item.Links, seenLinks, firstNonEmptyBili(g.Name, head), gURL)
				}
			}
		}
		if add.Match != nil {
			setCard("webpage", firstNonEmptyBili(add.Match.HeadText, "赛事"), add.Match.HeadText, "", add.Match.JumpURL)
		}
	}

	switch raw.Type {
	case "DYNAMIC_TYPE_AV":
		item.TypeLabel = "视频动态"
	case "DYNAMIC_TYPE_UGC_SEASON":
		item.TypeLabel = "合集动态"
		if len(item.Videos) == 0 && len(item.Images) == 0 {
			item.Degraded = true
		}
	case "DYNAMIC_TYPE_DRAW":
		item.TypeLabel = "图文动态"
	case "DYNAMIC_TYPE_WORD":
		item.TypeLabel = "文字动态"
	case "DYNAMIC_TYPE_ARTICLE":
		item.TypeLabel = "专栏动态"
	case "DYNAMIC_TYPE_LIVE_RCMD":
		item.TypeLabel = "直播动态"
		if item.Live == nil && (item.Card == nil || !strings.EqualFold(item.Card.Kind, "live")) {
			item.Degraded = true
		}
	case "DYNAMIC_TYPE_LIVE":
		item.TypeLabel = "直播分享"
		if item.Live == nil && (item.Card == nil || !strings.EqualFold(item.Card.Kind, "live")) {
			item.Degraded = true
		}
	case "DYNAMIC_TYPE_FORWARD":
		item.TypeLabel = "转发动态"
		if len(raw.Origin) > 0 && string(raw.Origin) != "null" {
			var origRaw rawDynamicEntry
			if err := json.Unmarshal(raw.Origin, &origRaw); err == nil && origRaw.IDStr != "" {
				origItem := parseDynamicEntry(origRaw)
				item.Origin = &origItem
				if len(item.Videos) == 0 && len(origItem.Videos) > 0 {
					item.Videos = append(item.Videos, origItem.Videos...)
				}
				if len(item.Images) == 0 && len(origItem.Images) > 0 {
					item.Images = append(item.Images, origItem.Images...)
				}
			}
		}
	default:
		if item.Blocked {
			item.TypeLabel = "充电专属动态"
		} else {
			// Graceful degradation for unsupported/future dynamic types.
			item.TypeLabel = "其他动态"
			item.Degraded = true
			if item.Text == "" && item.Title == "" {
				item.Text = fmt.Sprintf("暂不支持完整展示的动态类型 (%s)", raw.Type)
			}
		}
	}

	if item.Title == "" {
		item.Title = summarizeDynamicTitle(item)
	}
	return item
}

func summarizeDynamicTitle(item DynamicItem) string {
	if len(item.Videos) > 0 && item.Videos[0].Title != "" {
		return item.Videos[0].Title
	}
	txt := strings.TrimSpace(item.Text)
	if txt != "" {
		firstLine := strings.Split(txt, "\n")[0]
		runes := []rune(firstLine)
		if len(runes) > 36 {
			return string(runes[:36]) + "…"
		}
		return firstLine
	}
	if item.Author.Name != "" {
		return item.Author.Name + " 的" + item.TypeLabel
	}
	return item.TypeLabel
}
