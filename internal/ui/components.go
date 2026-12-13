package ui

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/live"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

// PostImage represents an image in a PostCard.
type PostImage struct {
	URL     string
	RelPath string
	Width   int
	Height  int
	Live    bool   // a live photo (实况): the still of a short motion clip
	LiveURL string // online motion clip of a live photo not cached yet
	IsGIF   bool   // animated GIF
}

// PostVideo represents a video card embedded in a PostCard.
type PostVideo struct {
	BVID       string
	Title      string
	Desc       string
	CoverURL   string
	RelCover   string
	RelVideo   string
	Duration   string
	ItemKey    string
	Cached     bool
	Status     string
	QualityTag string
}

// PostAudio represents a standalone audio-only attachment (e.g. Weibo 1034: AAC MP4)
// embedded in a PostCard or forwarded Origin box for both online and cached posts.
type PostAudio struct {
	Key         string
	Title       string
	Author      string
	DurationSec int
	ItemKey     string
	LocalFile   string
	OnlineURL   string
}

// PostThreadPart represents one tweet segment in a vertically connected
// author self-reply thread rendered inside a PostCard.
type PostThreadPart struct {
	ID                string
	AuthorUID         string
	AuthorName        string
	AuthorHandle      string
	AuthorFace        string
	PubTs             int64
	InReplyTo         *library.ItemReplyTarget
	Text              string
	Links             []service.TextLinkDTO
	URL               string
	Images            []PostImage
	NotePages         []douyinNoteRenderPage
	Video             *PostVideo
	XCard             *service.XRichCardDTO
	XArticle          *service.XArticleDTO
	LibArticle        *library.ItemArticle
	XPoll             *service.XPollSummaryDTO
	HLSOnlyNotice     string
	Origin            *PostCardData
	OriginUnavailable string
	LibOrigin         *library.ItemOrigin
	IsFocal           bool
	OnOpen            func()
}

const (
	// xThreadMaxInline is the maximum number of tweets in an X thread shown
	// fully expanded inline inside a PostCard before collapsing the tail.
	xThreadMaxInline = 4
	// xThreadCollapsedPreview is the number of leading tweets shown when an
	// X thread longer than xThreadMaxInline is collapsed in a PostCard.
	xThreadCollapsedPreview = 3
)

// PostBiliLiveCard represents a native Bilibili live room card embedded in a
// DYNAMIC_TYPE_LIVE_RCMD or DYNAMIC_TYPE_LIVE PostCard.
type PostBiliLiveCard struct {
	RoomID        int64
	Title         string
	Desc          string
	BadgeText     string
	LiveStatus    int // 1 = live, 2 = round, 0 = offline/unknown
	LiveStartTime int64
	CoverURL      string
	RelCover      string
	ItemKey       string
	URL           string
}

// PostCardData is the unified view-model for rendering social feed posts across
// /home, /user dynamics, /subscriptions updates, and /subscriptions cached.
type PostCardData struct {
	Key                 string
	ItemKey             string
	Site                string
	Kind                string // "video", "dynamic", "live"
	RawID               string
	Mid                 int64
	AuthorUID           string
	AuthorName          string
	AuthorHandle        string
	AuthorFace          string
	PubTs               int64
	TypeLabel           string
	Title               string
	Text                string
	Links               []service.TextLinkDTO
	URL                 string
	Pinned              bool
	IsEdited            bool
	IsOnlyFans          bool
	Blocked             bool
	BlockedHint         string
	Degraded            bool
	Cached              bool
	DotStatus           string
	DotLabel            string
	Images              []PostImage
	NotePages           []douyinNoteRenderPage
	Video               *PostVideo
	Audio               *PostAudio
	BiliLive            *PostBiliLiveCard
	Origin              *PostCardData
	OriginUnavailable   string
	InReplyTo           *library.ItemReplyTarget
	Unavailable         bool
	UnavailableReason   string
	Incomplete          bool
	VisibleLabel        string
	WeiboCard           *service.WeiboRichCardDTO
	WeiboCardLocalCover string
	WeiboMid            string
	WeiboCacheVia       *library.ItemVia
	XCard               *service.XRichCardDTO
	XArticle            *service.XArticleDTO
	LibArticle          *library.ItemArticle
	XPoll               *service.XPollSummaryDTO
	XStatusID           string
	XCacheVia           *library.ItemVia
	HLSOnlyNotice       string
	ThreadCount         int
	ThreadParts         []PostThreadPart
	OnOpenPost          func()
	DynItem             *bilibili.DynamicItem
	LibItem             *library.ItemMetadata
	InHomeFeed          bool
	Offline             bool
	LocalManage         bool // cached post with a local-only "⋯" (show in folder, delete)
	OpenBtnLabel        string
	CacheBtnLabel       string
}

func parseBilibiliMidUI(siteID, uid string) int64 {
	if normalizeSiteIDUI(siteID) != "bilibili" {
		return 0
	}
	id, err := strconv.ParseInt(strings.TrimSpace(uid), 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

func postAuthorUIDUI(post PostCardData) string {
	if uid := strings.TrimSpace(post.AuthorUID); uid != "" {
		return uid
	}
	if normalizeSiteIDUI(post.Site) == "bilibili" && post.Mid > 0 {
		return strconv.FormatInt(post.Mid, 10)
	}
	return ""
}

func subscriptionAccountName(sub subscription.Subscription, siteID, uid string) string {
	normSite := normalizeSiteIDUI(siteID)
	normUID := strings.TrimSpace(uid)
	if normUID == "" {
		return ""
	}
	for _, acc := range sub.Accounts {
		if normalizeSiteIDUI(acc.Site) == normSite && strings.TrimSpace(acc.UID) == normUID {
			if name := strings.TrimSpace(acc.Name); name != "" {
				return name
			}
		}
	}
	return ""
}

func subscriptionOwnsAccount(sub subscription.Subscription, siteID, uid string, mid int64) bool {
	normSite := normalizeSiteIDUI(siteID)
	normUID := strings.TrimSpace(uid)
	if normSite == "bilibili" && mid > 0 && sub.Mid == mid {
		return true
	}
	for _, acc := range sub.Accounts {
		accSite := normalizeSiteIDUI(acc.Site)
		accUID := strings.TrimSpace(acc.UID)
		if normUID != "" && accSite == normSite && accUID == normUID {
			return true
		}
		if normSite == "bilibili" && mid > 0 && accSite == "bilibili" && parseBilibiliMidUI(accSite, accUID) == mid {
			return true
		}
	}
	return false
}

// cachedViaAccount resolves the cached account (site, uid, mid, name) for a
// post cached via collaboration (ViaCollab) or, when includeForward is true,
// cross-account forward (ViaForward whose UID differs from the post's author,
// e.g. Weibo fast-retweets).
func cachedViaAccount(post PostCardData, includeForward bool) (viaSite, viaUID string, viaMid int64, viaName string, ok bool) {
	if post.LibItem == nil || post.LibItem.Via == nil {
		return "", "", 0, "", false
	}
	via := post.LibItem.Via
	viaUID = strings.TrimSpace(via.UID)
	if viaUID == "" {
		return "", "", 0, "", false
	}
	switch via.Reason {
	case library.ViaCollab:
	case library.ViaForward:
		if !includeForward || viaUID == postAuthorUIDUI(post) {
			return "", "", 0, "", false
		}
	default:
		return "", "", 0, "", false
	}
	viaSite = firstNonEmptyStrUI(via.Site, post.Site)
	viaMid = parseBilibiliMidUI(viaSite, viaUID)
	viaName = strings.TrimSpace(via.Name)
	return viaSite, viaUID, viaMid, viaName, true
}

// hasLocalAccountAvatar reports whether (siteID, uid) has a local avatar copy,
// reusing App.images (and its negative-miss cache) so steady frames never
// repeat AccountAvatarPath disk stats.
func (a *App) hasLocalAccountAvatar(siteID, uid string) bool {
	uid = strings.TrimSpace(uid)
	if a.backend == nil || uid == "" {
		return false
	}
	if a.imageQueue == nil {
		return a.backend.AccountAvatarPath(normalizeSiteIDUI(siteID), uid) != ""
	}
	bmp := a.lookupAccountAvatarBitmap(siteID, uid)
	pending := a.pendingLocalAvatar
	a.pendingLocalAvatar = false
	return bmp != nil || pending
}

// postCardAvatarSpec holds the resolved identity for the 40px left avatar of a
// PostCard.
type postCardAvatarSpec struct {
	site     string
	uid      string
	mid      int64
	name     string
	face     string
	isCollab bool
	viaSite  string
	viaUID   string
	viaName  string
}

// resolvePostCardAvatar resolves the 40px left avatar for a PostCard. For
// collaboration posts (ViaCollab) or cross-account forwards (ViaForward whose
// UID differs from the author, e.g. Weibo fast-retweets) shown on Home or
// Subscription Detail › 内容 (post.InHomeFeed), it displays the cached (via)
// account's avatar instead of the co-creator's/original author's, falling back
// to the subscription's primary account avatar when the via account lacks a local copy.
func (a *App) resolvePostCardAvatar(post PostCardData, homeSub subscription.Subscription, homeSubOK bool) postCardAvatarSpec {
	face := post.AuthorFace
	if post.Offline {
		face = ""
	}
	if !post.InHomeFeed {
		return postCardAvatarSpec{
			site: post.Site,
			uid:  post.AuthorUID,
			mid:  post.Mid,
			name: post.AuthorName,
			face: face,
		}
	}
	viaSite, viaUID, viaMid, rawViaName, ok := cachedViaAccount(post, true)
	if !ok {
		return postCardAvatarSpec{
			site: post.Site,
			uid:  post.AuthorUID,
			mid:  post.Mid,
			name: post.AuthorName,
			face: face,
		}
	}

	viaSub, viaSubOK := a.subscriptionForAuthor(viaSite, viaUID, viaMid)
	if !viaSubOK && homeSubOK && subscriptionOwnsAccount(homeSub, viaSite, viaUID, viaMid) {
		viaSub, viaSubOK = homeSub, true
	}
	matchedAccName := ""
	subName := ""
	if viaSubOK {
		matchedAccName = subscriptionAccountName(viaSub, viaSite, viaUID)
		subName = strings.TrimSpace(viaSub.Name)
	}
	viaName := firstNonEmptyStrUI(rawViaName, matchedAccName, subName, viaUID)

	avatarSite, avatarUID, avatarMid := viaSite, viaUID, viaMid
	if viaSubOK && !a.hasLocalAccountAvatar(avatarSite, avatarUID) {
		pSite, pUID := subscriptionPrimarySiteAndUID(viaSub)
		if pUID != "" && (normalizeSiteIDUI(pSite) != normalizeSiteIDUI(avatarSite) || pUID != avatarUID) && a.hasLocalAccountAvatar(pSite, pUID) {
			avatarSite = pSite
			avatarUID = pUID
			avatarMid = parseBilibiliMidUI(pSite, pUID)
		}
	}

	return postCardAvatarSpec{
		site:     avatarSite,
		uid:      avatarUID,
		mid:      avatarMid,
		name:     viaName,
		face:     "",
		isCollab: true,
		viaSite:  viaSite,
		viaUID:   viaUID,
		viaName:  viaName,
	}
}

// homePostSubscription is the subscription a Home post belongs to: for a
// co-creation cached for a subscribed account (via collab) or a cross-account
// forward (e.g. a Weibo fast-retweet), that cached account's subscription is
// resolved first before falling back to the post's author.
func (a *App) homePostSubscription(post PostCardData) (subscription.Subscription, bool) {
	if !post.InHomeFeed || a.CurrentRoute != RouteHome {
		return subscription.Subscription{}, false
	}
	if viaSite, viaUID, viaMid, _, ok := cachedViaAccount(post, true); ok {
		if sub, subOK := a.subscriptionForAuthor(viaSite, viaUID, viaMid); subOK {
			return sub, true
		}
	}
	if sub, ok := a.subscriptionForAuthor(post.Site, post.AuthorUID, post.Mid); ok {
		return sub, true
	}
	return subscription.Subscription{}, false
}

// renderAvatar renders a circular avatar with deterministic color + initial fallback and an optional orange live ring.
func (a *App) renderAvatar(c *ui.Context, name string, mid int64, size float32, liveRing bool, label string, onClick func(), faces ...string) ui.Element {
	return a.renderAvatarWithBitmap(c, name, mid, size, liveRing, label, onClick, nil, faces...)
}

// renderAvatarWithBitmap renders a circular avatar using customBmp when non-nil, falling back to remote face or colored initial.
func (a *App) renderAvatarWithBitmap(c *ui.Context, name string, mid int64, size float32, liveRing bool, label string, onClick func(), customBmp *ui.Bitmap, faces ...string) ui.Element {
	if size <= 0 {
		size = 40
	}
	bg := AvatarColor(name, mid)
	glyph := FirstGlyph(name)
	fontSz := max(12, size*0.42)
	skipRemote := a.pendingLocalAvatar
	a.pendingLocalAvatar = false
	bmp := customBmp
	if bmp == nil && !skipRemote {
		face := firstImageURL(faces)
		if face == "" {
			face = a.faceURL(mid)
		}
		bmp = a.lookupRemoteBitmap(face)
	}

	outerSize := size
	if liveRing {
		outerSize = size + 6
	}
	box := ui.ButtonBase(c).
		Size(outerSize, outerSize).
		Radius(outerSize / 2).
		Clip().
		Shrink(0).
		Justify(ui.Center).
		AlignItems(ui.Center)
	if label != "" {
		box.Label(label).Tooltip(label)
	} else if name != "" {
		tip := name
		if mid > 0 {
			tip = fmt.Sprintf("%s (UID %d)", name, mid)
		}
		box.Tooltip(tip)
	}
	box.Draw(func(p *ui.Painter, r ui.Rect) {
		if liveRing {
			p.Stroke(r, ColorLive, r.W/2, 2.0)
			inner := ui.Rect{X: r.X + 3, Y: r.Y + 3, W: r.W - 6, H: r.H - 6}
			p.Fill(inner, bg, inner.W/2)
		} else {
			p.Fill(r, bg, r.W/2)
		}
	})
	box.Children(func() {
		if bmp != nil {
			ui.Image(c, bmp).Size(size, size).Fit(ui.Cover).Radius(size / 2)
		} else {
			ui.Text(c, glyph).FontSize(fontSz).FontWeight(600).TextColor(ColorWhite).SingleLine()
		}
	})
	if onClick != nil && box.Clicked() {
		onClick()
	}
	return box
}

// renderMediaThumb renders a 16:9 or custom-sized rounded cover/thumbnail box with real local bitmap or stylized vector card.
func (a *App) renderMediaThumb(
	c *ui.Context,
	itemKey string,
	relPath string,
	title string,
	durationText string,
	dotStatus string,
	showPlayIcon bool,
	width float32,
	height float32,
	remoteURLs ...string,
) ui.Element {
	return a.renderMediaThumbWithBitmap(c, nil, itemKey, relPath, title, durationText, dotStatus, showPlayIcon, width, height, remoteURLs...)
}

// renderMediaThumbEdge renders a cover/thumbnail decoded to fit maxEdge pixels
// (e.g. avatarThumbEdge = 256 for small 96x58 task cards) instead of full 960px.
func (a *App) renderMediaThumbEdge(
	c *ui.Context,
	itemKey string,
	relPath string,
	maxEdge int,
	title string,
	durationText string,
	dotStatus string,
	showPlayIcon bool,
	width float32,
	height float32,
	remoteURLs ...string,
) ui.Element {
	bmp := a.lookupLocalBitmapEdge(itemKey, relPath, maxEdge)
	return a.renderMediaThumbWithBitmap(c, bmp, itemKey, "", title, durationText, dotStatus, showPlayIcon, width, height, remoteURLs...)
}

// renderMediaThumbWithBitmap renders a rounded cover/thumbnail box using customBmp if provided, or local/remote bitmap, falling back to stylized placeholder.
func (a *App) renderMediaThumbWithBitmap(
	c *ui.Context,
	customBmp *ui.Bitmap,
	itemKey string,
	relPath string,
	title string,
	durationText string,
	dotStatus string,
	showPlayIcon bool,
	width float32,
	height float32,
	remoteURLs ...string,
) ui.Element {
	bmp := customBmp
	if bmp == nil {
		bmp = a.lookupLocalBitmap(itemKey, relPath)
	}
	if bmp == nil {
		bmp = a.lookupRemoteBitmap(firstImageURL(remoteURLs))
	}
	pal := AvatarColor(title+itemKey, 0)
	fromCol := pal.Mix(ColorTextMain, 0.35)
	toCol := pal.Mix(ColorInfoBlue, 0.45)

	container := ui.Box(c).
		Height(height).
		Shrink(0).
		Radius(12).
		Border(1, ColorBorder).
		Clip()
	if width > 0 {
		container.Width(width).Shrink(0)
	} else {
		container.FillWidth()
	}

	container.Draw(func(p *ui.Painter, r ui.Rect) {
		if bmp == nil {
			p.FillGradient(r, ui.LinearGradient{
				From:  fromCol,
				To:    toCol,
				Angle: 135,
			}, 12)
			// Subtle decorative grid lines and play/video frame icon
			cx, cy := r.X+r.W/2, r.Y+r.H/2
			frameW, frameH := min(r.W*0.32, 56), min(r.H*0.36, 38)
			frameRect := ui.Rect{X: cx - frameW/2, Y: cy - frameH/2, W: frameW, H: frameH}
			p.Stroke(frameRect, ui.RGBA(255, 255, 255, 0.28), 6, 1.5)
		}
	})

	container.Children(func() {
		if bmp != nil {
			ui.Image(c, bmp).Absolute().Left(0).Top(0).Right(0).Bottom(0).Fit(ui.Cover)
		} else if title != "" && (width == 0 || width >= 180) {
			ui.Column(c).Absolute().Left(12).Top(12).Right(40).Children(func() {
				ui.Text(c, title).FontSize(13).FontWeight(600).TextColor(ui.RGBA(255, 255, 255, 0.92)).MaxLines(2)
			})
		}

		if showPlayIcon {
			playSz := float32(42)
			if height < 100 {
				playSz = 28
			}
			ui.Row(c).Absolute().Left(0).Top(0).Right(0).Bottom(0).Justify(ui.Center).AlignItems(ui.Center).Children(func() {
				ui.Box(c).Size(playSz, playSz).Radius(playSz / 2).Background(ui.RGBA(0, 0, 0, 0.58)).Center().Children(func() {
					DrawIcon(c, "play", playSz*0.48, ColorWhite, 2.0)
				})
			})
		}

		if dotStatus != "" && dotStatus != "none" {
			ui.Box(c).Absolute().Top(8).Right(8).Padding(2).Radius(999).Background(ui.RGBA(255, 255, 255, 0.9)).Children(func() {
				DrawStatusDot(c, dotStatus, "")
			})
		}

		if durationText != "" && durationText != "00:00" {
			ui.Box(c).Absolute().Bottom(8).Right(8).Padding(2, 7).Radius(5).Background(ui.RGBA(0, 0, 0, 0.74)).Children(func() {
				ui.Text(c, durationText).FontSize(11).FontWeight(600).TextColor(ColorWhite).SingleLine()
			})
		}
	})
	return container
}

// renderExpandableText renders post or video body text with clickable hyperlinks,
// 6-line / 280-char truncation, and an "展开 / 收起" toggle.
func (a *App) renderExpandableText(c *ui.Context, key string, text string) {
	a.renderExpandableTextWithLinks(c, key, text, nil, 15, ColorTextMain, false, false)
}

func (a *App) renderExpandableTextStyled(c *ui.Context, key string, text string, fontSize float32, textColor ui.Color) {
	a.renderExpandableTextWithLinks(c, key, text, nil, fontSize, textColor, false, false)
}

func (a *App) renderReplyContextHint(c *ui.Context, target *library.ItemReplyTarget, excludeIDs []string, label string, fontSize float32, allowInApp bool) {
	trimmed := strings.TrimSpace(formatReplyContextHint(target, excludeIDs))
	if trimmed == "" {
		return
	}
	sid := ""
	if target != nil {
		sid = strings.TrimSpace(target.StatusID)
	}
	statusURL, hasStatusURL := xReplyStatusURL(target)
	openParentTweet := func() {
		if allowInApp && sid != "" {
			a.OpenXPost(sid, "", "", "", "", statusURL)
			return
		}
		if hasStatusURL {
			a.openExternalURL(statusURL)
		}
	}

	row := ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(4).ClipX()
	if label != "" {
		row.Label(label)
	}
	row.Children(func() {
		if strings.HasPrefix(trimmed, "回复 @") {
			rawHandle := strings.TrimPrefix(trimmed, "回复 @")
			if profURL, ok := xProfileURLFromHandle(rawHandle); ok {
				btn := ui.ButtonBase(c).
					Label("回复目标：@" + rawHandle).
					Tooltip(profURL).
					Padding(0).
					Shrink(1).
					ClipX()
				col := ColorTextMuted
				if btn.Hovered() {
					col = ColorAccent
				}
				btn.Children(func() {
					ui.Text(c, trimmed).FontSize(fontSize).TextColor(col).SingleLine()
				})
				if btn.Clicked() {
					a.openExternalURL(profURL)
				}
			} else {
				ui.Text(c, trimmed).FontSize(fontSize).TextColor(ColorTextMuted).SingleLine().Shrink(1)
			}
			if hasStatusURL {
				ui.Text(c, "·").FontSize(fontSize).TextColor(ColorTextMuted).SingleLine().Shrink(0)
				parentBtn := ui.ButtonBase(c).
					Label("回复原帖：" + sid).
					Tooltip(statusURL).
					Padding(0).
					Shrink(0)
				pCol := ColorTextMuted
				if parentBtn.Hovered() {
					pCol = ColorAccent
				}
				parentBtn.Children(func() {
					ui.Text(c, "原帖").FontSize(fontSize).TextColor(pCol).SingleLine()
				})
				if parentBtn.Clicked() {
					openParentTweet()
				}
			}
			return
		}
		if hasStatusURL {
			parentBtn := ui.ButtonBase(c).
				Label("回复原帖：" + sid).
				Tooltip(statusURL).
				Padding(0).
				Shrink(1).
				ClipX()
			pCol := ColorTextMuted
			if parentBtn.Hovered() {
				pCol = ColorAccent
			}
			parentBtn.Children(func() {
				ui.Text(c, trimmed).FontSize(fontSize).TextColor(pCol).SingleLine()
			})
			if parentBtn.Clicked() {
				openParentTweet()
			}
			return
		}
		ui.Text(c, trimmed).FontSize(fontSize).TextColor(ColorTextMuted).SingleLine()
	})
}

func (a *App) renderExpandableTextForSite(
	c *ui.Context,
	key string,
	siteID string,
	text string,
	links []service.TextLinkDTO,
	fontSize float32,
	textColor ui.Color,
) {
	a.renderRichText(c, text, links, richTextOptions{
		ClampKey:   key,
		FontSize:   fontSize,
		LineHeight: LineHeightBody,
		TextColor:  textColor,
		Site:       siteID,
	})
}

func (a *App) renderExpandableTextWithLinks(
	c *ui.Context,
	key string,
	text string,
	links []service.TextLinkDTO,
	fontSize float32,
	textColor ui.Color,
	highlightHashtags bool,
	linkifyXEntities bool,
) {
	a.renderRichText(c, text, links, richTextOptions{
		ClampKey:          key,
		FontSize:          fontSize,
		LineHeight:        LineHeightBody,
		TextColor:         textColor,
		HighlightHashtags: highlightHashtags,
		LinkifyXEntities:  linkifyXEntities,
	})
}

// renderPostImageGrid shows a post's images as the site does: one image at its
// own proportions so nothing is cut off; two or more as square cells in two
// (2 or 4 images) or three columns, up to nine.
func (a *App) renderPostImageGrid(c *ui.Context, post PostCardData) {
	n := len(post.Images)
	if n == 0 {
		return
	}
	openAt := func(idx int) {
		urls := make([]string, n)
		rels := make([]string, n)
		liveURLs := make([]string, n)
		for i, img := range post.Images {
			if !post.Offline {
				urls[i] = img.URL
				liveURLs[i] = img.LiveURL
			}
			rels[i] = img.RelPath
		}
		a.openPostImageViewer(post.ItemKey, post.Site, urls, rels, liveURLs, idx)
	}

	if n == 1 {
		img := post.Images[0]
		bmp := a.postImageBitmap(post, img, thumbMaxEdge)
		ratio := imageRatio(img, bmp)
		cell := ui.ButtonBase(c).Label("查看图片 1").Radius(8).Clip().Shrink(0)
		if ratio < 1 {
			// Portrait: a fixed height, as wide as the image is.
			cell.Size(singleImageHeight*ratio, singleImageHeight)
		} else {
			cell.FillWidth().MaxWidth(singleImageMaxWidth).AspectRatio(ratio)
		}
		cell.Children(func() { a.renderPostImageCell(c, bmp, img) })
		if cell.Clicked() {
			openAt(0)
		}
		return
	}

	cols, maxW := 3, float32(gridMaxWidth3)
	if n == 2 || n == 4 {
		cols, maxW = 2, gridMaxWidth2
	}
	shown := min(n, 9)
	extra := n - shown
	ui.Grid(c).Columns(cols).Gap(4).FillWidth().MaxWidth(maxW).Children(func() {
		for idx := range shown {
			imageIdx := idx
			img := post.Images[imageIdx]
			cell := ui.ButtonBase(c).Label(fmt.Sprintf("查看图片 %d", imageIdx+1)).AspectRatio(1).Radius(6).Clip()
			cell.Children(func() {
				a.renderPostImageCell(c, a.postImageBitmap(post, img, gridThumbEdge), img)
				if extra > 0 && imageIdx == shown-1 {
					ui.Row(c).Absolute().Left(0).Top(0).Right(0).Bottom(0).Background(ui.RGBA(0, 0, 0, 0.55)).Justify(ui.Center).AlignItems(ui.Center).Children(func() {
						ui.Text(c, fmt.Sprintf("+%d", extra)).FontSize(18).FontWeight(600).TextColor(ColorWhite).SingleLine()
					})
				}
			})
			if cell.Clicked() {
				openAt(imageIdx)
			}
		}
	})
}

// Sizes of post images, close to the site's own layout.
const (
	singleImageHeight   = 360 // a portrait image
	singleImageMaxWidth = 480 // a landscape image
	gridMaxWidth2       = 400
	gridMaxWidth3       = 480
)

// postImageBitmap is the cached file when there is one, else the site's image.
func (a *App) postImageBitmap(post PostCardData, img PostImage, maxEdge int) *ui.Bitmap {
	if bmp := a.lookupLocalBitmapEdge(post.ItemKey, img.RelPath, maxEdge); bmp != nil {
		return bmp
	}
	if post.Offline {
		return nil
	}
	return a.lookupRemoteBitmap(img.URL)
}

// imageRatio is width / height from the recorded size or the loaded image,
// kept between a tall phone screenshot and a wide panorama.
func imageRatio(img PostImage, bmp *ui.Bitmap) float32 {
	w, h := float32(img.Width), float32(img.Height)
	if (w <= 0 || h <= 0) && bmp != nil {
		bw, bh := bmp.Size()
		w, h = float32(bw), float32(bh)
	}
	if w <= 0 || h <= 0 {
		return 4.0 / 3
	}
	return min(max(w/h, 0.5), 2.4)
}

// renderPostImageCell fills its parent with the image (a plain tile while it
// loads) and marks live photos.
func (a *App) renderPostImageCell(c *ui.Context, bmp *ui.Bitmap, img PostImage) {
	ui.Box(c).Absolute().Left(0).Top(0).Right(0).Bottom(0).Background(ColorBgSecondary).Children(func() {
		if bmp != nil {
			ui.Image(c, bmp).Absolute().Left(0).Top(0).Right(0).Bottom(0).Fit(ui.Cover)
		}
	})
	if img.Live {
		ui.Box(c).Absolute().Left(6).Top(6).Padding(1, 6).Radius(4).Background(ui.RGBA(0, 0, 0, 0.55)).Children(func() {
			ui.Text(c, "实况").FontSize(11).FontWeight(600).TextColor(ColorWhite).SingleLine()
		})
	} else if img.IsGIF {
		ui.Box(c).Absolute().Left(6).Top(6).Padding(1, 6).Radius(4).Background(ui.RGBA(0, 0, 0, 0.55)).Children(func() {
			ui.Text(c, "GIF").FontSize(11).FontWeight(600).TextColor(ColorWhite).SingleLine()
		})
	}
}

// renderPostCard renders a unified social-network PostCard (docs/ui.md §3, §3.1, §3.3).
func (a *App) renderPostCard(c *ui.Context, post PostCardData) {
	if len(post.ThreadParts) >= 2 {
		a.renderPostCardThread(c, post)
		return
	}

	cardRow := ui.Row(c).
		FillWidth().
		Padding(14, 16).
		Gap(12).
		AlignItems(ui.Start).
		BorderWidth(0, 0, 1, 0).
		BorderColor(ColorBorder).
		Background(ColorBgMain).
		ClipX()

	cardRow.Children(func() {
		homeSub, homeSubOK := a.homePostSubscription(post)
		avatar, openCreator, openAvatar := a.resolvePostCardNavigation(post, homeSub, homeSubOK)

		// Left: 40px circular creator avatar (shows the cached via account's
		// avatar for collab posts on Home / Subscription Detail › 内容).
		ui.Box(c).Label("作者头像：" + post.Key).Shrink(0).Children(func() {
			a.renderAccountAvatar(c, avatar.site, avatar.name, avatar.uid, avatar.mid, 40, false, "", openAvatar, avatar.face)
		})

		// Right: Main post column
		ui.Column(c).Grow(1).Basis(0).Gap(6).ClipX().Children(func() {
			// 1. Header line: Author · Site (on Home) · Relative Time · Type · Pinned · StatusDot
			a.renderPostCardHeaderRow(c, post, homeSub, homeSubOK, openCreator, post.PubTs)

			// 2. Title & Body Text
			postSite := normalizeSiteIDUI(post.Site)
			titleText := post.Title
			allowReplyInApp := !post.Offline && !post.InHomeFeed && !post.LocalManage
			a.renderReplyContextHint(c, post.InReplyTo, nil, "回复提示："+post.Key, 12, allowReplyInApp)
			bodyText := post.Text
			if titleText != "" && bodyText != "" && post.Kind == "dynamic" {
				if titleText == bodyText || textStartsWithTitleSummary(bodyText, titleText) {
					if _, titleHasRich := parseRichTextParagraphsForSite(postSite, bodyText, post.Links); titleHasRich {
						titleText = ""
					}
				}
			}
			if titleText != "" &&
				(post.Video == nil || titleText != post.Video.Title) &&
				(post.BiliLive == nil || strings.TrimSpace(titleText) != strings.TrimSpace(post.BiliLive.Title)) {
				if bodyText == "" {
					if _, titleHasRich := parseRichTextParagraphsForSite(postSite, titleText, post.Links); titleHasRich {
						a.renderRichText(c, titleText, post.Links, richTextOptions{
							MaxLines:   2,
							FontSize:   15,
							LineHeight: LineHeightCompact,
							TextColor:  ColorTextMain,
							Site:       postSite,
						})
					} else {
						ui.Text(c, titleText).FontSize(15).LineHeight(LineHeightCompact).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
					}
				} else {
					ui.Text(c, titleText).FontSize(15).LineHeight(LineHeightCompact).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
				}
			}
			if bodyText != "" && bodyText != titleText {
				a.renderExpandableTextForSite(c, post.Key, postSite, bodyText, post.Links, 15, ColorTextMain)
			}

			if post.Blocked {
				hint := firstNonEmptyStrUI(post.BlockedHint, "充电专属内容，当前登录账号未开通该 UP 主充电权益")
				ui.Row(c).Label("充电专属锁定提示："+post.Key).FillWidth().Padding(8, 12).Radius(8).Background(ColorWarnBg).Border(1, ColorDotYellow).AlignItems(ui.Center).Gap(6).Children(func() {
					DrawIcon(c, "alert-circle", 16, ColorTextMain, 1.75)
					ui.Text(c, hint).
						FontSize(13).LineHeight(LineHeightCompact).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
				})
			}

			if post.Degraded {
				ui.Row(c).FillWidth().Padding(8, 12).Radius(8).Background(ColorBgSecondary).AlignItems(ui.Center).Gap(6).Children(func() {
					DrawIcon(c, "alert-circle", 16, ColorTextMuted, 1.75)
					ui.Text(c, fmt.Sprintf("TRACE 暂不支持完整展示「%s」类型，可在浏览器中打开查看", post.TypeLabel)).
						FontSize(13).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(2)
				})
			}

			// 3. Attached Pages / Image 9-Grid + Audio / BGM Bar
			if len(post.NotePages) > 0 {
				a.renderNotePagesGrid(c, post.ItemKey, normalizeSiteIDUI(post.Site), post.NotePages, false)
				if post.LibItem != nil && post.LibItem.Music != nil {
					m := post.LibItem.Music
					hint := ""
					if m.File == "" {
						hint = "本机配乐文件缺失"
					}
					a.renderBGMBarForSite(c, postSite, "feed-bgm:"+post.Key, m.ID, m.Title, m.Author, m.Original, m.Duration, post.ItemKey, m.File, "", hint)
				}
			} else if len(post.Images) > 0 {
				a.renderPostImageGrid(c, post)
			} else if post.Video == nil && post.Audio != nil {
				localAudio := post.Audio.LocalFile
				if localAudio == "" && post.LibItem != nil && post.LibItem.Music != nil {
					localAudio = post.LibItem.Music.File
				}
				onlineAudio := post.Audio.OnlineURL
				if post.Offline || post.LocalManage {
					onlineAudio = ""
				}
				a.renderBGMBarForSite(c, postSite, firstNonEmptyStrUI(post.Audio.Key, "feed-audio:"+post.Key), "", firstNonEmptyStrUI(post.Audio.Title, "微博音频"), post.Audio.Author, false, post.Audio.DurationSec, firstNonEmptyStrUI(post.Audio.ItemKey, post.ItemKey), localAudio, onlineAudio, "")
			} else if post.Video == nil && post.LibItem != nil && post.LibItem.Music != nil && strings.TrimSpace(post.LibItem.Music.File) != "" {
				m := post.LibItem.Music
				a.renderBGMBarForSite(c, postSite, "feed-bgm:"+post.Key, m.ID, m.Title, m.Author, m.Original, firstPositiveIntUI(m.Duration, post.LibItem.Duration), post.ItemKey, m.File, "", "")
			}

			// 3a. Native Bilibili Live Dynamic Card (DYNAMIC_TYPE_LIVE_RCMD / DYNAMIC_TYPE_LIVE)
			if post.BiliLive != nil {
				a.renderBiliLiveCard(c, post, post.BiliLive, false)
			}

			// 3b. Rich Card (Weibo live/article/vote/music/webpage; non-Weibo sites omit Weibo-specific copy)
			if post.WeiboCard != nil {
				a.renderRichCardForSiteWithLocalCover(c, postSite, post.WeiboCard, post.Offline || post.LocalManage || post.InHomeFeed, post.ItemKey, post.WeiboCardLocalCover)
			}
			// 3c. X Article Preview / Poll / Rich Card / HLS-only Notice / Fallback Thread Hint
			if post.XArticle != nil || post.LibArticle != nil {
				a.renderXArticlePreviewCard(c, post)
			}
			xFallbackURL := post.URL
			if xFallbackURL == "" && postSite == "x" {
				xFallbackURL, _ = xStatusURL("", post.AuthorHandle, firstNonEmptyStrUI(post.XStatusID, post.RawID))
			}
			if post.XPoll != nil {
				a.renderXPollCard(c, post.XPoll, xFallbackURL, post.Offline || post.LocalManage)
			}
			if post.XCard != nil {
				a.renderXRichCard(c, post.XCard, xFallbackURL, post.Offline || post.LocalManage)
			}
			if post.HLSOnlyNotice != "" {
				a.renderXHLSOnlyNotice(c, post.HLSOnlyNotice, xFallbackURL, post.Offline || post.LocalManage)
			}
			if post.ThreadCount > 0 {
				threadHint := fmt.Sprintf("含 %d 条作者自回复串", post.ThreadCount)
				if post.OnOpenPost != nil && !post.Offline {
					tBtn := ui.ButtonBase(c).Padding(2, 0).Justify(ui.Start).Children(func() {
						ui.Text(c, threadHint+" · 查看完整串").FontSize(12).TextColor(ColorInfoBlue).SingleLine()
					})
					if tBtn.Clicked() {
						post.OnOpenPost()
					}
				} else {
					ui.Text(c, threadHint).FontSize(12).TextColor(ColorTextMuted).SingleLine()
				}
			}

			// 4. Attached Video Card (16:9 horizontal for Bilibili/live/Weibo, 3:4 vertical cover on left for Douyin video)
			if post.Video != nil {
				a.renderPostVideoCard(c, post, post.Video, false)
			}

			// 5. Forwarded Origin Quote Box
			a.renderPostOriginBox(c, post)
		})
	})
}

func (a *App) resolvePostCardNavigation(post PostCardData, homeSub subscription.Subscription, homeSubOK bool) (postCardAvatarSpec, func(), func()) {
	var openCreator func()
	// On Home the avatar opens the author's subscription (or the cached
	// via account's subscription for collab/cross-account posts); the user
	// page (a parse) only opens for an author without one.
	avatar := a.resolvePostCardAvatar(post, homeSub, homeSubOK)
	if homeSubOK {
		sub := homeSub
		openCreator = func() { a.OpenSubscriptionDetail(sub) }
	} else if !post.Offline {
		openCreator = func() {
			switch normalizeSiteIDUI(post.Site) {
			case "douyin":
				if post.AuthorUID != "" {
					a.OpenDouyinUser(post.AuthorUID, post.AuthorName)
				}
				return
			case "weibo":
				if post.AuthorUID != "" {
					a.OpenWeiboUser(post.AuthorUID, post.AuthorName)
				}
				return
			case "x":
				target := firstNonEmptyStrUI(post.AuthorUID, post.AuthorHandle)
				if target != "" {
					a.OpenXUser(target, post.AuthorName)
				}
				return
			}
			mid := post.Mid
			if mid <= 0 {
				mid = parseBilibiliMidUI(post.Site, post.AuthorUID)
			}
			if mid > 0 {
				a.OpenUser(mid, post.AuthorName)
			}
		}
	} else if authorURL, ok := offlineAuthorBrowserURL(post.Site, post.AuthorUID, post.AuthorHandle, post.Mid); ok {
		openCreator = func() { a.openExternalURL(authorURL) }
	}
	openAvatar := openCreator
	if avatar.isCollab {
		if homeSubOK {
			sub := homeSub
			openAvatar = func() { a.OpenSubscriptionDetail(sub) }
		} else if !post.Offline && a.CurrentRoute != RouteSubscriptions {
			viaSite, viaUID, viaName := avatar.viaSite, avatar.viaUID, avatar.viaName
			openAvatar = func() { a.openAccountUserPage(viaSite, viaUID, viaName) }
		} else if post.Offline {
			if viaURL, ok := offlineAuthorBrowserURL(avatar.viaSite, avatar.viaUID, "", avatar.mid); ok {
				openAvatar = func() { a.openExternalURL(viaURL) }
			} else {
				openAvatar = nil
			}
		} else {
			openAvatar = nil
		}
	}
	return avatar, openCreator, openAvatar
}

func (a *App) renderPostCardHeaderRow(c *ui.Context, post PostCardData, homeSub subscription.Subscription, homeSubOK bool, openCreator func(), pubTs int64) {
	ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).ClipX().Children(func() {
		ui.Row(c).AlignItems(ui.Center).Gap(6).Grow(1).Basis(0).ClipX().Children(func() {
			authorName := post.AuthorName
			if authorName == "" {
				switch normalizeSiteIDUI(post.Site) {
				case "douyin":
					authorName = "未知作者"
				case "weibo":
					authorName = "未知博主"
				case "x":
					authorName = "未知用户"
				default:
					authorName = "未知 UP 主"
				}
			}
			if openCreator != nil {
				authorBtn := ui.ButtonBase(c).Padding(0).Children(func() {
					ui.Text(c, authorName).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				})
				if authorBtn.Clicked() {
					openCreator()
				}
			} else {
				ui.Text(c, authorName).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			}
			if normalizeSiteIDUI(post.Site) == "x" {
				if h := strings.TrimPrefix(strings.TrimSpace(post.AuthorHandle), "@"); h != "" {
					handleClick := openCreator
					handleTip := ""
					if handleClick == nil {
						if profURL, ok := xProfileURLFromHandle(h); ok {
							handleTip = profURL
							handleClick = func() { a.openExternalURL(profURL) }
						}
					}
					a.renderXHeaderHandleButton(c, h, 13, "作者用户名："+post.Key, handleTip, handleClick)
				}
			}
			// On Home the subscription's name follows the account in
			// smaller accent text, unless it only repeats the account.
			if homeSubOK && strings.TrimSpace(homeSub.Name) != "" && strings.TrimSpace(homeSub.Name) != strings.TrimSpace(authorName) {
				subName := strings.TrimSpace(homeSub.Name)
				subBtn := ui.ButtonBase(c).Label("主页订阅名：" + post.Key).Padding(0).Shrink(1).Children(func() {
					ui.Text(c, subName).FontSize(13).FontWeight(500).TextColor(ColorAccent).SingleLine()
				})
				if subBtn.Clicked() {
					openCreator()
				}
			}
			if post.InHomeFeed {
				renderSiteSmallBadgeWithDot(c, post.Site, "主页作者站点："+post.Key)
			}

			if pubTs > 0 {
				rel := FormatRelativeTime(pubTs)
				exact := FormatTimestamp(pubTs)
				if post.OnOpenPost != nil {
					openBtn := ui.ButtonBase(c).Label(firstNonEmptyStrUI(post.OpenBtnLabel, "打开帖子："+post.Key)).Padding(0).Tooltip(exact).Children(func() {
						ui.Text(c, "· "+rel).FontSize(13).TextColor(ColorTextMuted).SingleLine()
					})
					if openBtn.Clicked() {
						post.OnOpenPost()
					}
				} else {
					ui.Text(c, "· "+rel).FontSize(13).TextColor(ColorTextMuted).Tooltip(exact).SingleLine()
				}
			} else if post.OnOpenPost != nil {
				openBtn := ui.ButtonBase(c).Label(firstNonEmptyStrUI(post.OpenBtnLabel, "打开帖子："+post.Key)).Padding(0).Children(func() {
					ui.Text(c, "· 详情").FontSize(13).TextColor(ColorInfoBlue).SingleLine()
				})
				if openBtn.Clicked() {
					post.OnOpenPost()
				}
			}
			if post.TypeLabel != "" {
				ui.Text(c, "· "+post.TypeLabel).FontSize(13).TextColor(ColorTextMuted).SingleLine()
			}
			if post.VisibleLabel != "" {
				ui.Box(c).Padding(1, 6).Radius(4).Background(ColorBgSecondary).Children(func() {
					ui.Text(c, post.VisibleLabel).FontSize(11).TextColor(ColorTextMuted).SingleLine()
				})
			}
			if post.IsEdited {
				ui.Box(c).Padding(1, 6).Radius(4).Background(ColorBgSecondary).Children(func() {
					ui.Text(c, "已编辑").FontSize(11).TextColor(ColorTextMuted).SingleLine()
				})
			}
			if post.Pinned {
				ui.Box(c).Padding(1, 6).Radius(4).Background(ColorAccentBg).Children(func() {
					ui.Text(c, "置顶").FontSize(11).FontWeight(600).TextColor(ColorAccent).SingleLine()
				})
			}
			if post.IsOnlyFans || post.Blocked {
				badgeText := "充电专属"
				badgeBg := ColorWarnBg
				badgeColor := ColorTextMain
				if post.IsOnlyFans && !post.Blocked {
					badgeText = "充电专属（已解锁）"
					badgeBg = ColorAccentBg
					badgeColor = ColorAccent
				}
				ui.Box(c).Padding(1, 6).Radius(4).Background(badgeBg).Children(func() {
					ui.Text(c, badgeText).FontSize(11).FontWeight(600).TextColor(badgeColor).SingleLine()
				})
			}
		})

		ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
			// One dot for the whole post: its own state and its
			// video's, the worse of the two (images and the video
			// card carry none). Home lists cached posts only and
			// draws no dot.
			if dot := postDotStatus(post); !post.InHomeFeed && dot != "" && dot != "none" {
				label := post.DotLabel
				if dot != post.DotStatus {
					label = ""
				}
				DrawStatusDot(c, dot, label)
			}
			if post.LocalManage && post.LibItem != nil {
				a.renderCachedPostMenu(c, post.Key, *post.LibItem)
			} else if post.Offline {
				if post.LibItem != nil {
					a.renderLibraryItemMoreMenu(c, *post.LibItem, 28)
				}
			} else if !post.InHomeFeed && post.Key != "" && postHasMenuItems(post) {
				open := a.PostMenuKey == post.Key
				MoreMenuButton(c, "帖子更多："+post.Key, 28, &open, func(m *ui.Menu) {
					a.postMenuItems(c, m, post)
				})
				keyedMenuOpen(&a.PostMenuKey, post.Key, open)
			}
		})
	})
}

// renderPostCardThread renders an X author self-reply thread inside a PostCard
// using X-style vertically stacked tweets linked by a 2px vertical line beneath
// each circular avatar (no line beneath the final tweet; DEC-090).
func (a *App) renderPostCardThread(c *ui.Context, post PostCardData) {
	homeSub, homeSubOK := a.homePostSubscription(post)
	avatar, openCreator, openAvatar := a.resolvePostCardNavigation(post, homeSub, homeSubOK)

	total := len(post.ThreadParts)
	expandKey := "thread:" + post.Key
	expanded := a.ExpandedPosts != nil && a.ExpandedPosts[expandKey]
	visibleParts := post.ThreadParts
	hiddenCount := 0
	if total > xThreadMaxInline && !expanded {
		visibleParts = post.ThreadParts[:xThreadCollapsedPreview]
		hiddenCount = total - xThreadCollapsedPreview
	}

	focalIdx := -1
	for i := range post.ThreadParts {
		if post.ThreadParts[i].IsFocal {
			focalIdx = i
			break
		}
	}
	if focalIdx < 0 {
		focalIdx = 0
	}

	threadIDs := make([]string, 0, len(post.ThreadParts))
	for _, pt := range post.ThreadParts {
		if id := strings.TrimSpace(pt.ID); id != "" {
			threadIDs = append(threadIDs, id)
		}
	}

	ui.Column(c).
		Label("X自回复串卡片："+post.Key).
		FillWidth().
		Padding(14, 16).
		Gap(0).
		BorderWidth(0, 0, 1, 0).
		BorderColor(ColorBorder).
		Background(ColorBgMain).
		ClipX().
		Children(func() {
			for idx, part := range visibleParts {
				tp := part
				isFirst := idx == 0
				isLastVisible := idx == len(visibleParts)-1
				hasConnectorBelow := !isLastVisible || hiddenCount > 0
				bottomPad := float32(0)
				if !isLastVisible {
					bottomPad = 12
				} else if hiddenCount > 0 {
					bottomPad = 8
				}

				partAuthorName := firstNonEmptyStrUI(tp.AuthorName, post.AuthorName, "未知用户")
				partHandle := strings.TrimPrefix(strings.TrimSpace(firstNonEmptyStrUI(tp.AuthorHandle, post.AuthorHandle)), "@")
				partAuthorUID := firstNonEmptyStrUI(tp.AuthorUID, post.AuthorUID)
				partFace := tp.AuthorFace
				if post.Offline || post.InHomeFeed {
					partFace = ""
				} else if partFace == "" {
					partFace = avatar.face
				}
				partAvatarSite := post.Site
				partAvatarUID := partAuthorUID
				partAvatarMid := post.Mid
				partAvatarName := partAuthorName
				partOpenAvatar := openCreator
				if isFirst || (partAuthorUID == post.AuthorUID && avatar.isCollab) {
					partAvatarSite = avatar.site
					partAvatarUID = avatar.uid
					partAvatarMid = avatar.mid
					partAvatarName = avatar.name
					if isFirst {
						partFace = avatar.face
						partOpenAvatar = openAvatar
					}
				}
				partOpenCreator := openCreator
				if !isFirst && !post.Offline && !homeSubOK && (partAuthorUID != "" || partHandle != "") {
					target := firstNonEmptyStrUI(partAuthorUID, partHandle)
					nameCopy := partAuthorName
					partOpenCreator = func() { a.OpenXUser(target, nameCopy) }
					partOpenAvatar = partOpenCreator
				}

				rowLabel := fmt.Sprintf("X串节点：%s:%d", post.Key, idx+1)
				ui.Row(c).Label(rowLabel).FillWidth().Gap(12).AlignItems(ui.Stretch).ClipX().Children(func() {
					// Left avatar column (40px circular avatar + 2px vertical connector when not last).
					ui.Column(c).Width(40).Shrink(0).AlignItems(ui.Center).Children(func() {
						avatarLabel := "作者头像：" + post.Key
						if !isFirst {
							avatarLabel = fmt.Sprintf("作者头像：%s:%d", post.Key, idx+1)
						}
						ui.Box(c).Label(avatarLabel).Shrink(0).Children(func() {
							a.renderAccountAvatar(c, partAvatarSite, partAvatarName, partAvatarUID, partAvatarMid, 40, false, "", partOpenAvatar, partFace)
						})
						if hasConnectorBelow {
							renderXThreadConnectorLine(c, 40, fmt.Sprintf("X串连线：%s:%d", post.Key, idx+1))
						}
					})

					// Right content column.
					ui.Column(c).Grow(1).Basis(0).Gap(6).Padding(0, 0, bottomPad, 0).ClipX().Children(func() {
						if isFirst {
							pubTs := tp.PubTs
							if pubTs <= 0 {
								pubTs = post.PubTs
							}
							a.renderPostCardHeaderRow(c, post, homeSub, homeSubOK, openCreator, pubTs)
						} else {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
								if partOpenCreator != nil {
									authorBtn := ui.ButtonBase(c).Padding(0).Children(func() {
										ui.Text(c, partAuthorName).FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine()
									})
									if authorBtn.Clicked() {
										partOpenCreator()
									}
								} else {
									ui.Text(c, partAuthorName).FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine()
								}
								if partHandle != "" {
									partHandleClick := partOpenCreator
									partHandleTip := ""
									if partHandleClick == nil {
										if profURL, ok := xProfileURLFromHandle(partHandle); ok {
											partHandleTip = profURL
											partHandleClick = func() { a.openExternalURL(profURL) }
										}
									}
									a.renderXHeaderHandleButton(c, partHandle, 13, fmt.Sprintf("作者用户名：%s:%d", post.Key, idx+1), partHandleTip, partHandleClick)
								}
								if tp.PubTs > 0 {
									rel := FormatRelativeTime(tp.PubTs)
									exact := FormatTimestamp(tp.PubTs)
									if tp.OnOpen != nil && !post.Offline {
										openBtn := ui.ButtonBase(c).Label(fmt.Sprintf("打开X串节点：%s:%d", post.Key, idx+1)).Padding(0).Tooltip(exact).Children(func() {
											ui.Text(c, "· "+rel).FontSize(13).TextColor(ColorTextMuted).SingleLine()
										})
										if openBtn.Clicked() {
											tp.OnOpen()
										}
									} else {
										ui.Text(c, "· "+rel).FontSize(13).TextColor(ColorTextMuted).Tooltip(exact).SingleLine()
									}
								}
							})
						}

						if isFirst {
							replyTarget := tp.InReplyTo
							if replyTarget == nil {
								replyTarget = post.InReplyTo
							}
							allowReplyInApp := !post.Offline && !post.InHomeFeed && !post.LocalManage
							a.renderReplyContextHint(c, replyTarget, threadIDs, "回复提示："+post.Key, 12, allowReplyInApp)
						}
						if strings.TrimSpace(tp.Text) != "" {
							a.renderExpandableTextForSite(c, fmt.Sprintf("%s:part:%d", post.Key, idx), normalizeSiteIDUI(post.Site), tp.Text, tp.Links, 15, ColorTextMain)
						}

						if len(tp.NotePages) > 0 {
							a.renderNotePagesGrid(c, post.ItemKey, normalizeSiteIDUI(post.Site), tp.NotePages, false)
						} else if len(tp.Images) > 0 {
							a.renderPostImageGrid(c, PostCardData{
								ItemKey: post.ItemKey,
								Site:    post.Site,
								Offline: post.Offline || post.InHomeFeed,
								Images:  tp.Images,
							})
						}
						if tp.Video != nil {
							a.renderPostVideoCard(c, post, tp.Video, false)
						}

						partURL := firstNonEmptyStrUI(tp.URL, post.URL)
						if tp.XPoll != nil {
							a.renderXPollCard(c, tp.XPoll, partURL, post.Offline || post.LocalManage)
						}
						if tp.XCard != nil {
							a.renderXRichCard(c, tp.XCard, partURL, post.Offline || post.LocalManage)
						}
						if tp.HLSOnlyNotice != "" {
							a.renderXHLSOnlyNotice(c, tp.HLSOnlyNotice, partURL, post.Offline || post.LocalManage)
						}

						if idx == focalIdx {
							a.renderPostOriginBox(c, post)
						} else if (tp.Origin != nil || tp.OriginUnavailable != "") && !samePostOriginCard(tp.Origin, post.Origin) {
							a.renderPostOriginBox(c, PostCardData{
								Key:               fmt.Sprintf("%s:part:%d", post.Key, idx+1),
								ItemKey:           post.ItemKey,
								Site:              post.Site,
								InHomeFeed:        post.InHomeFeed,
								Offline:           post.Offline,
								LocalManage:       post.LocalManage,
								Origin:            tp.Origin,
								OriginUnavailable: tp.OriginUnavailable,
							})
						}
					})
				})
			}

			// Long thread inline expand / collapse toggle (no bulky buttons, matching rich_text 展开/收起).
			if hiddenCount > 0 {
				ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Center).ClipX().Children(func() {
					renderXThreadEllipsisDots(c, 40)
					btn := ui.ButtonBase(c).
						Label("展开自回复串："+post.Key).
						Padding(4, 0).
						Justify(ui.Start).
						Children(func() {
							ui.Text(c, fmt.Sprintf("展开其余 %d 条自回复", hiddenCount)).
								FontSize(13).FontWeight(600).TextColor(ColorAccent).SingleLine()
						})
					if btn.Clicked() {
						if a.ExpandedPosts == nil {
							a.ExpandedPosts = make(map[string]bool)
						}
						a.ExpandedPosts[expandKey] = true
					}
				})
			} else if total > xThreadMaxInline && expanded {
				ui.Row(c).FillWidth().Padding(6, 0, 0, 52).AlignItems(ui.Center).ClipX().Children(func() {
					btn := ui.ButtonBase(c).
						Label("收起自回复串："+post.Key).
						Padding(2, 0).
						Justify(ui.Start).
						Children(func() {
							ui.Text(c, "收起自回复串").
								FontSize(13).FontWeight(600).TextColor(ColorAccent).SingleLine()
						})
					if btn.Clicked() {
						if a.ExpandedPosts == nil {
							a.ExpandedPosts = make(map[string]bool)
						}
						a.ExpandedPosts[expandKey] = false
					}
				})
			}
		})
}

func formatReplyContextHint(target *library.ItemReplyTarget, excludeIDs []string) string {
	if target == nil {
		return ""
	}
	sid := strings.TrimSpace(target.StatusID)
	if sid != "" {
		for _, id := range excludeIDs {
			if strings.TrimSpace(id) == sid {
				return ""
			}
		}
	}
	handle := strings.TrimPrefix(strings.TrimSpace(target.ScreenName), "@")
	if handle != "" {
		return "回复 @" + handle
	}
	if sid != "" || strings.TrimSpace(target.UserID) != "" {
		return "回复一条帖子"
	}
	return ""
}

func samePostOriginCard(a, b *PostCardData) bool {
	if a == nil || b == nil {
		return false
	}
	aid := firstNonEmptyStrUI(a.XStatusID, a.WeiboMid, a.RawID)
	bid := firstNonEmptyStrUI(b.XStatusID, b.WeiboMid, b.RawID)
	return aid != "" && aid == bid
}

func (a *App) renderPostOriginBox(c *ui.Context, post PostCardData) {
	a.renderPostOriginBoxDepth(c, post, 0)
}

func (a *App) renderPostOriginBoxDepth(c *ui.Context, post PostCardData, depth int) {
	if post.Origin != nil && !post.Origin.Unavailable {
		orig := post.Origin
		origSite := normalizeSiteIDUI(firstNonEmptyStrUI(orig.Site, post.Site))
		origMediaOffline := post.Offline || orig.Offline || post.LocalManage
		origFace := orig.AuthorFace
		if origMediaOffline {
			origFace = ""
		}
		origAuthorName := firstNonEmptyStrUI(orig.AuthorName, "原博主")
		if origSite == "x" {
			origAuthorName = firstNonEmptyStrUI(orig.AuthorName, orig.AuthorHandle, "原帖作者")
		}
		origItemKey := firstNonEmptyStrUI(orig.ItemKey, post.ItemKey)
		origMid := orig.Mid
		if origMid <= 0 {
			origMid = parseBilibiliMidUI(origSite, orig.AuthorUID)
		}
		isOnlineInApp := !post.Offline && !post.InHomeFeed && !post.LocalManage
		var openOrigAuthor func()
		origAuthorTip := ""
		if !post.Offline {
			if post.InHomeFeed && a.CurrentRoute == RouteHome {
				if sub, ok := a.subscriptionForAuthor(origSite, orig.AuthorUID, origMid); ok {
					subCopy := sub
					openOrigAuthor = func() { a.OpenSubscriptionDetail(subCopy) }
				}
			}
			if openOrigAuthor == nil {
				switch origSite {
				case "bilibili":
					if isOnlineInApp && origMid > 0 {
						openOrigAuthor = func() { a.OpenUser(origMid, origAuthorName) }
					} else if spaceURL, ok := bilibiliSpaceURL(origMid); ok {
						origAuthorTip = spaceURL
						openOrigAuthor = func() { a.openExternalURL(spaceURL) }
					}
				case "weibo":
					if origUID := strings.TrimSpace(orig.AuthorUID); origUID != "" {
						openOrigAuthor = func() { a.OpenWeiboUser(origUID, origAuthorName) }
					}
				case "x":
					if strings.TrimSpace(orig.AuthorUID) != "" || strings.TrimSpace(orig.AuthorHandle) != "" {
						origTarget := firstNonEmptyStrUI(orig.AuthorUID, orig.AuthorHandle)
						openOrigAuthor = func() { a.OpenXUser(origTarget, origAuthorName) }
					}
				case "douyin":
					if origUID := strings.TrimSpace(orig.AuthorUID); origUID != "" {
						if isOnlineInApp {
							openOrigAuthor = func() { a.OpenDouyinUser(origUID, origAuthorName) }
						} else if u, ok := douyinUserURL(origUID); ok {
							origAuthorTip = u
							openOrigAuthor = func() { a.openExternalURL(u) }
						}
					}
				}
			}
		} else if authorURL, ok := offlineAuthorBrowserURL(origSite, orig.AuthorUID, orig.AuthorHandle, origMid); ok {
			origAuthorTip = authorURL
			openOrigAuthor = func() { a.openExternalURL(authorURL) }
		}

		origPostID := firstNonEmptyStrUI(orig.XStatusID, orig.WeiboMid, orig.RawID)
		var openOrigPost func()
		origPostText, origPostLabel, origPostTip := "", "", ""
		if isOnlineInApp {
			switch origSite {
			case "x":
				if origPostID != "" {
					origURL, _ := xStatusURL(orig.URL, orig.AuthorHandle, origPostID)
					origPostText = "打开原帖"
					origPostLabel = "打开原帖：" + post.Key
					if depth > 0 {
						origPostLabel = "打开内层原帖：" + post.Key
					}
					openOrigPost = func() {
						a.OpenXPost(origPostID, clampRunes(firstNonEmptyStrUI(orig.Text, orig.Title), 40), origAuthorName, orig.AuthorUID, "", origURL)
					}
				}
			case "weibo":
				if origPostID != "" {
					origURL, _ := weiboPostURL(orig.URL, origPostID)
					origPostText = "打开原帖"
					origPostLabel = "打开原帖：" + post.Key
					if depth > 0 {
						origPostLabel = "打开内层原帖：" + post.Key
					}
					openOrigPost = func() {
						a.OpenWeiboPost(origPostID, clampRunes(firstNonEmptyStrUI(orig.Text, orig.Title), 40), origAuthorName, orig.AuthorUID, "", origURL)
					}
				}
			default:
				if origURL, ok := originPostBrowserURL(origSite, orig.URL, origPostID, orig.AuthorHandle); ok {
					origPostText = "原内容"
					origPostLabel = "打开原内容：" + post.Key
					if depth > 0 {
						origPostLabel = "打开内层原内容：" + post.Key
					}
					origPostTip = origURL
					openOrigPost = func() { a.openExternalURL(origURL) }
				}
			}
		} else if origURL, ok := originPostBrowserURL(origSite, orig.URL, origPostID, orig.AuthorHandle); ok {
			origPostText = "原内容"
			origPostLabel = "打开原内容：" + post.Key
			if depth > 0 {
				origPostLabel = "打开内层原内容：" + post.Key
			}
			origPostTip = origURL
			openOrigPost = func() { a.openExternalURL(origURL) }
		}

		bg := ColorBgMain
		padV, padH := float32(10), float32(12)
		radius := float32(12)
		if depth > 0 {
			bg = ColorBgSecondary
			padV, padH = 8, 10
			radius = 8
		}
		box := ui.Column(c).
			FillWidth().
			Padding(padV, padH).
			Radius(radius).
			Background(bg).
			Border(1, ColorBorder).
			Gap(6).
			ClipX()
		if post.Key != "" {
			if depth == 0 {
				box.Label("转发原内容：" + post.Key)
			} else {
				box.Label("内层引用：" + post.Key)
			}
		}
		box.Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).ClipX().Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(6).Grow(1).Basis(0).ClipX().Children(func() {
					avatarSize := float32(20)
					if depth > 0 {
						avatarSize = 18
					}
					a.renderAccountAvatar(c, origSite, origAuthorName, orig.AuthorUID, origMid, avatarSize, false, "", openOrigAuthor, origFace)
					origAuthorLabel := "原帖作者：" + post.Key
					if depth > 0 {
						origAuthorLabel = "内层原帖作者：" + post.Key
					}
					if openOrigAuthor != nil {
						btn := ui.ButtonBase(c).Label(origAuthorLabel).Padding(0).Shrink(1).ClipX()
						if origAuthorTip != "" {
							btn.Tooltip(origAuthorTip)
						}
						col := ColorTextMain
						if btn.Hovered() {
							col = ColorAccent
						}
						btn.Children(func() {
							display := "@" + origAuthorName
							if origSite == "x" {
								display = origAuthorName
							}
							ui.Text(c, display).FontSize(13).FontWeight(600).TextColor(col).SingleLine()
						})
						if btn.Clicked() {
							openOrigAuthor()
						}
					} else {
						display := "@" + origAuthorName
						if origSite == "x" {
							display = origAuthorName
						}
						ui.Text(c, display).FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					}
					if origSite == "x" {
						if h := strings.TrimPrefix(strings.TrimSpace(orig.AuthorHandle), "@"); h != "" {
							origHandleClick := openOrigAuthor
							origHandleTip := origAuthorTip
							if origHandleClick == nil {
								if profURL, ok := xProfileURLFromHandle(h); ok {
									origHandleTip = profURL
									origHandleClick = func() { a.openExternalURL(profURL) }
								}
							}
							origHandleLabel := "原帖用户名：" + post.Key
							if depth > 0 {
								origHandleLabel = "内层原帖用户名：" + post.Key
							}
							a.renderXHeaderHandleButton(c, h, 12, origHandleLabel, origHandleTip, origHandleClick)
						}
					}
					if depth == 0 && orig.TypeLabel != "" {
						ui.Text(c, "· "+orig.TypeLabel).FontSize(12).TextColor(ColorTextMuted).SingleLine().Shrink(0)
					}
					if orig.PubTs > 0 {
						ui.Text(c, "· "+FormatRelativeTime(orig.PubTs)).
							FontSize(12).
							TextColor(ColorTextMuted).
							Tooltip(FormatTimestamp(orig.PubTs)).
							SingleLine().
							Shrink(0)
					}
				})
				if openOrigPost != nil {
					jumpBtn := ui.ButtonBase(c).Label(origPostLabel).Padding(2, 6).Radius(6).Shrink(0)
					if origPostTip != "" {
						jumpBtn.Tooltip(origPostTip)
					}
					jCol := ColorTextMuted
					if jumpBtn.Hovered() {
						jumpBtn.Background(ColorHover)
						jCol = ColorAccent
					}
					jumpBtn.Children(func() {
						ui.Text(c, origPostText).FontSize(12).FontWeight(500).TextColor(jCol).SingleLine()
					})
					if jumpBtn.Clicked() {
						openOrigPost()
					}
				}
			})
			a.renderReplyContextHint(c, orig.InReplyTo, nil, "", 11, isOnlineInApp)
			origTitle := orig.Title
			origBody := orig.Text
			if origTitle != "" && origBody != "" {
				if origTitle == origBody || textStartsWithTitleSummary(origBody, origTitle) {
					if _, hasRich := parseRichTextParagraphsForSite(origSite, origBody, orig.Links); hasRich {
						origTitle = ""
					}
				}
			}
			if origTitle != "" &&
				(orig.Video == nil || origTitle != orig.Video.Title) &&
				(orig.BiliLive == nil || strings.TrimSpace(origTitle) != strings.TrimSpace(orig.BiliLive.Title)) {
				if origBody == "" {
					if _, hasRich := parseRichTextParagraphsForSite(origSite, origTitle, orig.Links); hasRich {
						a.renderRichText(c, origTitle, orig.Links, richTextOptions{
							MaxLines:   2,
							FontSize:   13,
							LineHeight: LineHeightCompact,
							TextColor:  ColorTextMain,
							Site:       origSite,
						})
					} else {
						ui.Text(c, origTitle).FontSize(13).LineHeight(LineHeightCompact).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
					}
				} else {
					ui.Text(c, origTitle).FontSize(13).LineHeight(LineHeightCompact).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
				}
			}
			if origBody != "" && origBody != origTitle {
				if depth > 0 {
					a.renderRichText(c, origBody, orig.Links, richTextOptions{
						MaxLines:   4,
						FontSize:   13,
						LineHeight: LineHeightCompact,
						TextColor:  ColorTextMain,
						Site:       origSite,
					})
				} else {
					a.renderExpandableTextForSite(c, post.Key+":orig", origSite, origBody, orig.Links, 14, ColorTextMain)
				}
			}
			if len(orig.NotePages) > 0 {
				a.renderNotePagesGrid(c, origItemKey, origSite, orig.NotePages, false)
			} else if len(orig.Images) > 0 {
				a.renderPostImageGrid(c, PostCardData{
					ItemKey: origItemKey,
					Site:    origSite,
					Offline: origMediaOffline,
					Images:  orig.Images,
				})
			}
			if orig.Audio != nil {
				origOnlineAudio := orig.Audio.OnlineURL
				if origMediaOffline {
					origOnlineAudio = ""
				}
				a.renderBGMBarForSite(c, origSite, firstNonEmptyStrUI(orig.Audio.Key, "feed-orig-audio:"+post.Key), "", firstNonEmptyStrUI(orig.Audio.Title, "微博音频"), firstNonEmptyStrUI(orig.Audio.Author, origAuthorName), false, orig.Audio.DurationSec, firstNonEmptyStrUI(orig.Audio.ItemKey, origItemKey), orig.Audio.LocalFile, origOnlineAudio, "")
			}
			if orig.Video != nil {
				labelPrefix := "播放原视频卡片："
				if depth > 0 {
					labelPrefix = "播放内层原视频卡片："
				}
				a.renderPostVideoCardWithPrefix(c, post, orig.Video, true, labelPrefix)
			}
			if orig.BiliLive != nil {
				a.renderBiliLiveCard(c, PostCardData{
					Key:         firstNonEmptyStrUI(orig.Key, post.Key+":orig"),
					ItemKey:     origItemKey,
					Site:        origSite,
					RawID:       firstNonEmptyStrUI(orig.RawID, post.RawID),
					Offline:     origMediaOffline,
					LocalManage: post.LocalManage,
					InHomeFeed:  post.InHomeFeed,
				}, orig.BiliLive, true)
			}
			if orig.WeiboCard != nil {
				a.renderRichCardForSiteWithLocalCover(c, origSite, orig.WeiboCard, origMediaOffline, origItemKey, orig.WeiboCardLocalCover)
			}
			origFallbackURL := orig.URL
			if origFallbackURL == "" && origSite == "x" {
				origFallbackURL, _ = xStatusURL("", orig.AuthorHandle, firstNonEmptyStrUI(orig.XStatusID, orig.RawID))
			}
			if orig.XPoll != nil {
				a.renderXPollCard(c, orig.XPoll, origFallbackURL, origMediaOffline)
			}
			if orig.XCard != nil {
				a.renderXRichCard(c, orig.XCard, origFallbackURL, origMediaOffline)
			}
			if orig.HLSOnlyNotice != "" {
				a.renderXHLSOnlyNotice(c, orig.HLSOnlyNotice, origFallbackURL, origMediaOffline)
			}
			// Strictly cap nested origin display at 1 level (DEC-091).
			if depth == 0 && (orig.Origin != nil || orig.OriginUnavailable != "") {
				a.renderPostOriginBoxDepth(c, PostCardData{
					Key:               post.Key,
					ItemKey:           origItemKey,
					Site:              origSite,
					InHomeFeed:        post.InHomeFeed,
					Offline:           post.Offline,
					LocalManage:       post.LocalManage,
					OnOpenPost:        post.OnOpenPost,
					Origin:            orig.Origin,
					OriginUnavailable: orig.OriginUnavailable,
				}, depth+1)
			}
			if orig.Incomplete && !post.Offline {
				hintText, hintLabel := "原微博含更多文字或媒体，点开查看完整内容", "原微博未完整提示："
				if origSite == "x" {
					hintText, hintLabel = xQuoteRefOnlyListNotice, "X引用帖子未取回提示："
				}
				hintLabel += post.Key
				if depth > 0 {
					hintLabel += ":nested"
				}
				if post.OnOpenPost != nil {
					hintBtn := ui.ButtonBase(c).Label(hintLabel).Padding(2, 0).Justify(ui.Start).AlignItems(ui.Start).Children(func() {
						ui.Text(c, hintText).FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorInfoBlue).MaxLines(2)
					})
					if hintBtn.Clicked() {
						post.OnOpenPost()
					}
				} else {
					ui.Box(c).Label(hintLabel).FillWidth().Children(func() {
						ui.Text(c, hintText).FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(2)
					})
				}
			}
		})
	} else if unavailableText := func() string {
		if post.Origin != nil && post.Origin.Unavailable {
			fallback := "原微博已删除或不可查看"
			if normalizeSiteIDUI(post.Site) == "x" {
				fallback = "原帖已删除或不可查看"
			}
			return firstNonEmptyStrUI(post.Origin.UnavailableReason, post.OriginUnavailable, fallback)
		}
		return strings.TrimSpace(post.OriginUnavailable)
	}(); unavailableText != "" {
		notice := ui.Row(c).
			FillWidth().
			Padding(10, 12).
			Radius(12).
			Background(ColorBgSecondary).
			Border(1, ColorBorder).
			AlignItems(ui.Center).
			Gap(6).
			ClipX()
		if post.Key != "" {
			notice.Label("转发原内容不可用：" + post.Key)
		}
		notice.Children(func() {
			DrawIcon(c, "alert-circle", 15, ColorTextMuted, 1.75)
			ui.Text(c, unavailableText).FontSize(13).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(2)
		})
	}
}

func (a *App) renderPostVideoCard(c *ui.Context, post PostCardData, v *PostVideo, isOrigin bool) {
	labelPrefix := "播放视频卡片："
	if isOrigin {
		labelPrefix = "播放原视频卡片："
	}
	a.renderPostVideoCardWithPrefix(c, post, v, isOrigin, labelPrefix)
}

func (a *App) renderPostVideoCardWithPrefix(c *ui.Context, post PostCardData, v *PostVideo, isOrigin bool, labelPrefix string) {
	if v == nil {
		return
	}
	isDouyinVideo := !isOrigin && normalizeSiteIDUI(post.Site) == "douyin" && post.Kind == "video"
	coverW := float32(videoCoverWidth)
	coverH := float32(videoCoverWidth * 9 / 16)
	if isDouyinVideo {
		coverW = 108
		coverH = 144
	}
	vCard := ui.ButtonBase(c).
		Label(labelPrefix+firstNonEmptyStrUI(v.ItemKey, v.BVID, post.Key)).
		FillWidth().
		Radius(10).
		Border(1, ColorBorder).
		Background(ColorBgMain).
		Clip()
	if vCard.Hovered() {
		vCard.Background(ColorHover)
	}
	coverURL := v.CoverURL
	if post.Offline || post.LocalManage {
		coverURL = ""
	}
	vCard.Children(func() {
		ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Start).ClipX().Children(func() {
			// No title on the placeholder: it is beside the cover.
			a.renderMediaThumb(c, v.ItemKey, v.RelCover, "", v.Duration, "", v.Cached, coverW, coverH, coverURL)
			ui.Column(c).Grow(1).Basis(0).Padding(10, 12, 10, 0).Gap(4).ClipX().Children(func() {
				ui.Text(c, v.Title).FontSize(14).LineHeight(LineHeightCompact).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
				if desc := strings.TrimSpace(v.Desc); desc != "" && desc != "-" {
					ui.Text(c, desc).FontSize(13).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(2)
				}
				if v.QualityTag != "" {
					ui.Text(c, v.QualityTag).FontSize(12).TextColor(ColorTextMuted).SingleLine()
				}
			})
		})
	})
	if vCard.Clicked() {
		if v.Cached && v.ItemKey != "" {
			it, ok, err := a.backend.GetLibraryItem(v.ItemKey)
			if err != nil {
				a.showError(err)
			} else if ok {
				if v.RelVideo != "" {
					a.openPlayerFile(it, v.RelVideo)
				} else {
					a.OpenPlayerOverlay(it)
				}
			}
		} else if !post.Offline {
			if isDouyinVideo {
				a.OpenDouyinWork(v.BVID, "video", v.Title, post.AuthorName, post.AuthorUID, v.CoverURL, v.Duration)
			} else if normalizeSiteIDUI(post.Site) == "weibo" {
				if post.OnOpenPost != nil {
					post.OnOpenPost()
				} else if post.WeiboMid != "" {
					a.OpenWeiboPost(post.WeiboMid, v.Title, post.AuthorName, post.AuthorUID, v.CoverURL, post.URL)
				} else if isOrigin && post.Origin != nil && post.Origin.WeiboMid != "" {
					a.OpenWeiboPost(post.Origin.WeiboMid, v.Title, post.Origin.AuthorName, post.Origin.AuthorUID, v.CoverURL, post.Origin.URL)
				} else if v.BVID != "" {
					a.OpenWeiboVideo(v.BVID, v.Title, post.AuthorName, post.AuthorUID, v.CoverURL, v.Duration)
				}
			} else if normalizeSiteIDUI(post.Site) == "x" {
				if post.OnOpenPost != nil {
					post.OnOpenPost()
				} else if post.XStatusID != "" {
					a.OpenXPost(post.XStatusID, v.Title, post.AuthorName, post.AuthorUID, v.CoverURL, post.URL)
				} else if isOrigin && post.Origin != nil && post.Origin.XStatusID != "" {
					a.OpenXPost(post.Origin.XStatusID, v.Title, post.Origin.AuthorName, post.Origin.AuthorUID, v.CoverURL, post.Origin.URL)
				}
			} else if a.CurrentRoute == RouteUser && a.CurrentUser != nil {
				a.openVideoFor(v.BVID, v.Title, post.AuthorName, post.Mid, v.CoverURL, v.Duration, a.CurrentUser.Mid)
			} else {
				a.OpenVideo(v.BVID, v.Title, post.AuthorName, post.Mid, v.CoverURL, v.Duration)
			}
		}
	}
}

// videoCoverWidth is the width of a video's cover in a post.
const videoCoverWidth = 200

func (a *App) findBilibiliLiveRoom(roomID int64) (live.RoomState, bool) {
	if roomID <= 0 {
		return live.RoomState{}, false
	}
	for _, rm := range a.LiveRooms {
		if rm.RoomID == roomID || (rm.ShortID > 0 && rm.ShortID == roomID) {
			return rm, true
		}
	}
	return live.RoomState{}, false
}

// renderBiliLiveCard renders a native Bilibili live dynamic card (16:9 cover with
// status badge, title, area · watched subtitle, open-in-browser link, and direct
// record/stop button when online + live).
func (a *App) renderBiliLiveCard(c *ui.Context, post PostCardData, card *PostBiliLiveCard, isOrigin bool) {
	if card == nil {
		return
	}
	offline := post.Offline || post.LocalManage || post.InHomeFeed
	rm, hasRoom := a.findBilibiliLiveRoom(card.RoomID)
	recording := !offline && hasRoom && rm.Recording
	isLive := card.LiveStatus == 1
	targetRoomID := card.RoomID
	if hasRoom && rm.RoomID > 0 {
		targetRoomID = rm.RoomID
	}

	badgeText := strings.TrimSpace(card.BadgeText)
	if badgeText == "" {
		switch {
		case isLive || recording:
			badgeText = "直播中"
		case card.LiveStatus == 2:
			badgeText = "轮播中"
		default:
			badgeText = "直播"
		}
	}
	badgeBg := ui.RGBA(0, 0, 0, 0.65)
	if isLive || recording || badgeText == "直播中" {
		badgeBg = ColorLive
	}

	coverW, coverH := float32(160), float32(90)
	if isOrigin {
		coverW, coverH = 136, 76
	}
	coverRemote := card.CoverURL
	if offline {
		coverRemote = ""
	}
	targetURL := strings.TrimSpace(card.URL)
	if targetURL == "" && card.RoomID > 0 {
		targetURL = fmt.Sprintf("https://live.bilibili.com/%d", card.RoomID)
	}
	cleanURL, hasURL := ValidateSafeJumpURL(targetURL)

	title := firstNonEmptyStrUI(card.Title, post.Title, "哔哩哔哩直播")
	desc := strings.TrimSpace(card.Desc)
	qualSpec := ""
	if recording {
		qualSpec = bilibili.FormatLiveQualitySpec(rm.QualityName, rm.Quality, rm.Codec)
	}
	labelKey := firstNonEmptyStrUI(post.RawID, post.Key, strconv.FormatInt(targetRoomID, 10))
	showRecordBtn := !offline && targetRoomID > 0 && (recording || isLive)

	ui.Column(c).
		Label("B站直播动态卡片："+labelKey).
		FillWidth().
		Radius(12).
		Background(ColorBgMain).
		Border(1, ColorBorder).
		Clip().
		Children(func() {
			ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Start).ClipX().Children(func() {
				ui.Box(c).Size(coverW, coverH).Shrink(0).Children(func() {
					a.renderMediaThumb(c, card.ItemKey, card.RelCover, "", "", "", false, coverW, coverH, coverRemote)
					ui.Box(c).Absolute().Top(6).Left(6).Padding(2, 6).Radius(4).Background(badgeBg).Children(func() {
						ui.Text(c, badgeText).FontSize(11).FontWeight(600).TextColor(ColorWhite).SingleLine()
					})
				})
				ui.Column(c).Grow(1).Basis(0).Padding(10, 12, 8, 0).Gap(4).ClipX().Children(func() {
					ui.Text(c, title).FontSize(14).LineHeight(LineHeightCompact).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
					if desc != "" {
						ui.Text(c, desc).FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(2)
					}
					if card.RoomID > 0 {
						roomMeta := fmt.Sprintf("直播间 %d", card.RoomID)
						if qualSpec != "" {
							roomMeta += " · " + qualSpec
						}
						metaCol := ColorTextMuted
						if recording {
							metaCol = ColorLive
						}
						ui.Text(c, roomMeta).FontSize(12).TextColor(metaCol).SingleLine()
					}
				})
			})
			if showRecordBtn || hasURL {
				ui.Row(c).
					FillWidth().
					Padding(8, 12).
					BorderWidth(1, 0, 0, 0).
					BorderColor(ColorBorder).
					Background(ColorBgSecondary).
					AlignItems(ui.Center).
					Justify(ui.End).
					Gap(8).
					Wrap().
					ClipX().
					Children(func() {
						if showRecordBtn {
							if recording {
								stopKey := fmt.Sprintf("live-stop-%d", targetRoomID)
								if DangerOutlinePillButton(c, "停止录制", "直播动态停止录制："+labelKey).Disabled(a.isPending(stopKey)).Clicked() {
									a.stopLiveRecording(targetRoomID)
								}
							} else {
								startKey := fmt.Sprintf("live-start-%d", targetRoomID)
								if AccentPillButton(c, "录制", "直播动态开始录制："+labelKey).Disabled(a.isPending(startKey)).Clicked() {
									a.startLiveRecording(targetRoomID)
								}
							}
						}
						if hasURL {
							if OutlinePillButton(c, "在浏览器中打开", "直播动态在浏览器中打开："+labelKey).Clicked() {
								a.openExternalURL(cleanURL)
							}
						}
					})
			}
		})
}

// postDotStatus is the single status shown for a post: the worse of the
// post's own state and its video's (failed, then caching, then partial, then
// complete). A post whose video is only partly cached is yellow.
func postDotStatus(post PostCardData) string {
	dot := post.DotStatus
	if post.Video != nil && dotRank(post.Video.Status) > dotRank(dot) {
		dot = post.Video.Status
	}
	return dot
}

func dotRank(status string) int {
	switch {
	case status == "" || status == "none":
		return 0
	case status == "green" || status == "completed" || status == "complete":
		return 1
	case status == "yellow" || status == "partial" || status == "upgrade" || strings.HasPrefix(status, "paused"):
		return 2
	case statusInProgress(status):
		return 3
	default:
		return 4
	}
}

func postTargetURL(post PostCardData) string {
	targetURL := strings.TrimSpace(post.URL)
	if targetURL == "" && post.RawID != "" {
		if isSyntheticLocalID(post.RawID) {
			return ""
		}
		switch normalizeSiteIDUI(post.Site) {
		case "douyin":
			switch post.Kind {
			case "dynamic":
				targetURL = "https://www.douyin.com/note/" + post.RawID
			case "live":
				if post.LibItem != nil && post.LibItem.Live != nil && post.LibItem.Live.WebRID != "" {
					targetURL = "https://live.douyin.com/" + post.LibItem.Live.WebRID
				}
			default:
				targetURL = "https://www.douyin.com/video/" + post.RawID
			}
		case "weibo":
			if post.Kind == "video" {
				targetURL = "https://weibo.com/tv/show/" + post.RawID
			} else {
				targetURL = "https://weibo.com/detail/" + post.RawID
			}
		case "x":
			targetURL = "https://x.com/i/web/status/" + post.RawID
		default:
			switch post.Kind {
			case "video":
				targetURL = "https://www.bilibili.com/video/" + post.RawID
			case "dynamic":
				targetURL = "https://t.bilibili.com/" + post.RawID
			case "live":
				if post.LibItem != nil && post.LibItem.Live != nil && post.LibItem.Live.RoomID > 0 {
					targetURL = fmt.Sprintf("https://live.bilibili.com/%d", post.LibItem.Live.RoomID)
				}
			}
		}
	}
	return targetURL
}

func postIsUncacheable(post PostCardData) bool {
	if post.Blocked {
		return true
	}
	if post.DynItem != nil && strings.EqualFold(strings.TrimSpace(post.DynItem.Type), "DYNAMIC_TYPE_LIVE_RCMD") {
		return true
	}
	return false
}

func postHasMenuItems(post PostCardData) bool {
	if !postIsUncacheable(post) && !post.Cached && (post.DotStatus == "" || post.DotStatus == "none") && post.CacheBtnLabel != "" {
		return true
	}
	return postTargetURL(post) != ""
}

// postMenuItems fills a post's "⋯" menu: caching an uncached post, then the
// browser and the link. Posts carry no text buttons of their own.
func (a *App) postMenuItems(c *ui.Context, m *ui.Menu, post PostCardData) {
	if !postIsUncacheable(post) && !post.Cached && (post.DotStatus == "" || post.DotStatus == "none") && post.CacheBtnLabel != "" {
		if m.Item("缓存").Chosen() {
			a.cachePost(post)
		}
	}
	targetURL := postTargetURL(post)
	if targetURL == "" {
		return
	}
	if m.Item("在浏览器中打开").Chosen() {
		a.openExternalURL(targetURL)
	}
	if m.Item("复制链接").Chosen() {
		c.WriteClipboard(targetURL)
		a.notifyInfo("已复制链接")
	}
}

// cachePost queues an uncached post off the UI thread: a Douyin work,
// a Weibo post/video, a Bilibili dynamic with its linked videos, or a Bilibili video.
func (a *App) cachePost(post PostCardData) {
	if postIsUncacheable(post) {
		return
	}
	switch normalizeSiteIDUI(post.Site) {
	case "douyin":
		if post.RawID != "" {
			a.cacheDouyinWorkNow(post.RawID)
		}
		return
	case "weibo":
		if post.RawID != "" {
			if post.Kind == "video" {
				a.cacheWeiboVideoNow(post.RawID)
			} else {
				a.cacheWeiboPostNow(post.RawID, post.WeiboCacheVia)
			}
		}
		return
	case "x":
		if post.RawID != "" {
			a.cacheXPostNow(post.RawID, post.XCacheVia)
		}
		return
	}
	backend := a.backend
	if post.DynItem != nil {
		dynCopy := *post.DynItem
		requestGuarded(a, "cache-dyn:"+dynCopy.ID, nil, func(ctx context.Context) (struct{}, error) {
			_, err := backend.EnqueueDynamicCache(ctx, download.DynamicEnqueueRequest{
				DynamicID:         dynCopy.ID,
				Item:              &dynCopy,
				CacheLinkedVideos: true,
			})
			return struct{}{}, err
		}, func(struct{}) {
			a.notifyInfo("已加入缓存队列：" + dynCopy.ID)
			a.RefreshData()
		}, func(err error) {
			a.showError(err)
			a.RefreshData()
		})
	} else if post.Kind == "video" && post.RawID != "" {
		bvid := post.RawID
		requestGuarded(a, "cache-vid:"+bvid, nil, func(ctx context.Context) (struct{}, error) {
			_, err := backend.EnqueueVideoCache(ctx, download.VideoEnqueueRequest{BVID: bvid})
			return struct{}{}, err
		}, func(struct{}) {
			a.notifyInfo("已加入缓存队列：" + bvid)
			a.RefreshData()
		}, func(err error) {
			a.showError(err)
			a.RefreshData()
		})
	}
}
