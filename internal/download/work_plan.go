package download

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// WorkPlanOptions carries user quality and codec preferences when planning a site download.
type WorkPlanOptions struct {
	VideoQuality string
	CodecOrder   []string
	Source       string
}

// PlannedNotePage describes one 1-based page in a Douyin/Weibo/X image or mixed note.
type PlannedNotePage struct {
	OriginalSize      bool `json:"-"`
	Index             int
	Kind              string // "image", "gif", "live_photo", "video", "unknown"
	MediaID           string `json:"mediaId,omitempty"`
	FromOrigin        bool
	FromNestedOrigin  bool
	HLSOnly           bool
	UnavailableReason string
	UnknownKind       string
	UnknownReason     string
	Width             int
	Height            int
	VideoWidth        int
	VideoHeight       int
	DurationSec       int
	ImageURLs         []string
	WatermarkFreeURL  string `json:"-"`
	VideoURLs         []string
	HLSURLs           []string `json:"-"`
	OriginalURLs      []string // untranscoded source (原画), tried before VideoURLs
	NeedSetToken      bool
	Gear              string
	QualityName       string
	Codec             string
	DynamicRange      string
	FPS               int
	Bitrate           int64
	ExpectedSize      int64
}

// effectiveVideoDims returns the video/motion stream dimensions for a page.
// When VideoWidth/VideoHeight are set they take precedence so Live Photos and
// mixed-note video pages never conflate still/cover image dimensions with the
// video/motion stream. For Live Photo pages where VideoWidth/VideoHeight are
// unset, return (0, 0) instead of falling back to still-photo dimensions.
func (p PlannedNotePage) effectiveVideoDims() (int, int) {
	if p.VideoWidth > 0 && p.VideoHeight > 0 {
		return p.VideoWidth, p.VideoHeight
	}
	kind := strings.ToLower(strings.TrimSpace(p.Kind))
	if kind == "live_photo" || kind == "motion" {
		return 0, 0
	}
	return p.Width, p.Height
}

// PlannedOrigin records an embedded quoted/origin post snapshot (e.g. on a
// self-reply thread part) with at most 1 nested inner origin (DEC-091).
type PlannedOrigin struct {
	Site              site.ID
	ID                string
	CanonicalURL      string
	AuthorUID         string
	AuthorUniqueID    string
	AuthorName        string
	AuthorFace        string
	PubTs             int64
	Text              string
	Links             []site.TextLink
	Card              *site.RichCardSummary
	InReplyTo         *site.ReplyTarget
	Origin            *site.NestedOriginSummary
	Unavailable       bool
	UnavailableReason string
}

// PlannedThreadPart describes one author self-reply segment saved into the same item (e.g. X threads).
type PlannedThreadPart struct {
	ID           string
	PubTs        int64
	Text         string
	Links        []site.TextLink
	MediaIndexes []int
	Origin       *PlannedOrigin
}

// PlannedMusic describes background music metadata and candidate URLs on a Douyin note.
type PlannedMusic struct {
	ID          string
	Title       string
	Author      string
	DurationSec int
	Original    bool
	CoverURLs   []string
	PlayURLs    []string
}

// PlannedArticleBlock describes one ordered rich-text, inline-image, or
// embedded-tweet block of an X Article scheduled for download (DEC-093).
type PlannedArticleBlock struct {
	Type      string
	Text      string
	Links     []site.TextLink
	ImageURLs []string
	Width     int
	Height    int
	MediaID   string
	TweetID   string
}

// PlannedArticle holds structured blocks and ephemeral CDN URLs for caching an X Article.
type PlannedArticle struct {
	Title       string
	PlainText   string
	CoverURLs   []string
	CoverWidth  int
	CoverHeight int
	Blocks      []PlannedArticleBlock
}

// PlannedEditImage describes one public unsigned image snapshot attached to a
// historical edit revision (e.g. Weibo /ajax/statuses/editHistory, DEC-094).
type PlannedEditImage struct {
	PicID     string
	Kind      string // "image", "gif", "live_photo"
	Width     int
	Height    int
	ImageURLs []string
}

// PlannedEditRevision describes one historical revision of an edited post
// scheduled for offline archival alongside the current version (DEC-094).
type PlannedEditRevision struct {
	Version int
	EditTs  int64
	Text    string
	Links   []site.TextLink
	Images  []PlannedEditImage
}

// WorkDownloadPlan holds rich metadata and ephemeral CDN URLs for caching a Douyin, Weibo, or X work.
type WorkDownloadPlan struct {
	Site                    site.ID
	ItemKey                 string // optional canonical key override (e.g. "weibo:dynamic:<mid>", "weibo:video:<oid>", "x:dynamic:<status_id>")
	Kind                    string // "video" or "dynamic" ("note" / "image_note" normalized to "dynamic")
	TargetID                string
	Title                   string
	Desc                    string
	Links                   []site.TextLink
	CanonicalURL            string
	PubTs                   int64
	DurationSec             int
	AuthorUID               string
	AuthorUniqueID          string
	AuthorName              string
	AuthorFace              string
	CoverURLs               []string
	VideoURLs               []string
	HLSURLs                 []string `json:"-"`
	AudioURLs               []string
	AudioOnly               bool
	HLSOnly                 bool
	NeedSetToken            bool
	OriginalURLs            []string // untranscoded source (原画), tried before VideoURLs
	VideoGear               string
	QualityName             string
	Codec                   string
	DynamicRange            string
	Width                   int
	Height                  int
	FPS                     int
	Bitrate                 int64
	ExpectedSize            int64
	AvailableGears          []string
	DowngradeHint           string
	IsForward               bool
	IsQuote                 bool
	IsFastRetweet           bool
	InReplyTo               *site.ReplyTarget
	OriginID                string
	OriginMblogID           string
	OriginCanonicalURL      string
	OriginAuthorUID         string
	OriginAuthorUniqueID    string
	OriginAuthorName        string
	OriginAuthorFace        string
	OriginPubTs             int64
	OriginText              string
	OriginLinks             []site.TextLink
	OriginVideoTitle        string
	OriginUnavailable       bool
	OriginUnavailableReason string
	OriginCard              *site.RichCardSummary
	OriginInReplyTo         *site.ReplyTarget
	OriginOrigin            *site.NestedOriginSummary
	Card                    *site.RichCardSummary
	VideoFromOrigin         bool
	VideoFromNestedOrigin   bool
	VisibleType             int
	VisibleLabel            string
	Pages                   []PlannedNotePage
	Thread                  []PlannedThreadPart
	Article                 *PlannedArticle
	Music                   *PlannedMusic
	MediaID                 string                // clean platform media ID for single-video works
	EditTs                  int64                 // sanitized remote edit timestamp
	EditCount               int                   // sanitized remote edit counter
	EditHistory             []PlannedEditRevision // optional historical revisions (DEC-094)
	AssetIDs                []string              // sanitized ordered platform asset IDs
	ConflictResolution      string                // explicit "keep_both" or "use_remote" when resolving a conflict
	ForceOverwrite          bool                  `json:"-"` // explicit manual-only force redownload & atomic overwrite (DEC-079)
	Transport               site.MediaTransportSpec
}

// WorkPlanner plans rich work downloads for a site without exposing site-private packages to download.
type WorkPlanner interface {
	SiteID() site.ID
	PlanWorkDownload(ctx context.Context, targetID string, opts WorkPlanOptions) (WorkDownloadPlan, error)
}

// SiteAuthChecker is an optional interface implemented by planners that enforce login before enqueueing.
type SiteAuthChecker interface {
	RequireAuth(action string) error
}

// SiteErrorReporter is an optional interface implemented by planners that track automatic-request errors.
type SiteErrorReporter interface {
	ReportAutomaticError(ctx context.Context, err error)
}

// PlayURLResolver is an optional interface implemented by planners that can
// resolve an authenticated main-site play redirector URL (e.g.
// www.douyin.com/aweme/v1/play/) into a cookieless CDN media URL.
type PlayURLResolver interface {
	ResolvePlayRedirect(ctx context.Context, playURL string) (string, error)
}

// RegisterSitePlanner registers a cross-site DownloadPlanner (upgrading automatically if it also implements WorkPlanner).
func (m *Manager) RegisterSitePlanner(planner site.DownloadPlanner) {
	if planner == nil {
		return
	}
	if wp, ok := planner.(WorkPlanner); ok {
		m.RegisterWorkPlanner(wp)
		return
	}
	m.RegisterWorkPlanner(&basicSitePlannerAdapter{inner: planner})
}

// RegisterWorkPlanner registers a rich WorkPlanner for its SiteID.
func (m *Manager) RegisterWorkPlanner(planner WorkPlanner) {
	if planner == nil {
		return
	}
	m.mu.Lock()
	m.planners[planner.SiteID()] = planner
	m.mu.Unlock()
}

func (m *Manager) getWorkPlanner(siteID site.ID) (WorkPlanner, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.planners[siteID]
	return p, ok
}

type basicSitePlannerAdapter struct {
	inner site.DownloadPlanner
}

func (a *basicSitePlannerAdapter) SiteID() site.ID {
	return a.inner.SiteID()
}

func (a *basicSitePlannerAdapter) RequireAuth(action string) error {
	if checker, ok := a.inner.(SiteAuthChecker); ok {
		return checker.RequireAuth(action)
	}
	return nil
}

func (a *basicSitePlannerAdapter) ReportAutomaticError(ctx context.Context, err error) {
	if rep, ok := a.inner.(SiteErrorReporter); ok {
		rep.ReportAutomaticError(ctx, err)
	}
}

func (a *basicSitePlannerAdapter) ResolvePlayRedirect(ctx context.Context, playURL string) (string, error) {
	if res, ok := a.inner.(PlayURLResolver); ok {
		return res.ResolvePlayRedirect(ctx, playURL)
	}
	return "", &site.Error{Site: a.inner.SiteID(), Kind: site.ErrKindUnavailable, Message: "不支持解析播放跳转地址"}
}

func (a *basicSitePlannerAdapter) PlanWorkDownload(ctx context.Context, targetID string, _ WorkPlanOptions) (WorkDownloadPlan, error) {
	p, err := a.inner.PlanDownload(ctx, targetID, 1)
	if err != nil {
		return WorkDownloadPlan{}, err
	}
	return convertSiteDownloadPlan(p), nil
}

// WorkDownloadPlanFromSite converts a cross-site site.DownloadPlan into a rich WorkDownloadPlan.
func WorkDownloadPlanFromSite(p site.DownloadPlan) WorkDownloadPlan {
	return convertSiteDownloadPlan(p)
}

func convertSiteDownloadPlan(p site.DownloadPlan) WorkDownloadPlan {
	kind := "video"
	hlsOnly := false
	if p.Site == site.Weibo {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(p.ItemKey)), "weibo:video:") ||
			strings.EqualFold(strings.TrimSpace(p.Kind), "video") {
			kind = "video"
		} else {
			kind = "dynamic"
		}
		if strings.EqualFold(strings.TrimSpace(p.Kind), "hls_only") {
			hlsOnly = true
		}
	} else if p.Site == site.X {
		kind = "dynamic"
		if strings.EqualFold(strings.TrimSpace(p.Kind), "hls_only") {
			hlsOnly = true
		}
	} else if p.Kind == "image_note" || p.Kind == "note" || p.Kind == "dynamic" || len(p.Images) > 0 {
		kind = "dynamic"
	}
	canonicalURL := strings.TrimSpace(p.CanonicalURL)
	if canonicalURL == "" && p.TargetID != "" {
		switch p.Site {
		case site.Douyin:
			if kind == "dynamic" {
				canonicalURL = "https://www.douyin.com/note/" + p.TargetID
			} else {
				canonicalURL = "https://www.douyin.com/video/" + p.TargetID
			}
		case site.Weibo:
			if kind == "video" {
				canonicalURL = "https://weibo.com/tv/show/" + strings.Replace(p.TargetID, "1034_", "1034:", 1)
			} else {
				canonicalURL = "https://weibo.com/detail/" + p.TargetID
			}
		case site.X:
			canonicalURL = "https://x.com/i/web/status/" + p.TargetID
		}
	}
	pages := make([]PlannedNotePage, 0, len(p.Images))
	for i, img := range p.Images {
		idx := img.Index
		if idx <= 0 {
			idx = i + 1
		}
		pageKind := strings.ToLower(strings.TrimSpace(img.MediaRole))
		pageHLSOnly := false
		switch pageKind {
		case "image", "gif", "live_photo", "motion", "video":
		case "animated_gif":
			pageKind = "gif"
		case "hls_only":
			pageKind = "video"
			pageHLSOnly = true
		default:
			if len(img.VideoURLs) > 0 {
				pageKind = "live_photo"
			} else {
				pageKind = "image"
			}
		}
		pages = append(pages, PlannedNotePage{
			Index:             idx,
			Kind:              pageKind,
			FromOrigin:        img.FromOrigin,
			FromNestedOrigin:  img.FromNestedOrigin,
			OriginalSize:      img.OriginalSize,
			HLSOnly:           pageHLSOnly,
			UnavailableReason: img.UnavailableReason,
			Width:             img.Width,
			Height:            img.Height,
			VideoWidth:        img.VideoWidth,
			VideoHeight:       img.VideoHeight,
			DurationSec:       img.DurationSec,
			ImageURLs:         append([]string(nil), img.ImageURLs...),
			WatermarkFreeURL:  img.WatermarkFreeURL,
			VideoURLs:         append([]string(nil), img.VideoURLs...),
			HLSURLs:           append([]string(nil), img.HLSURLs...),
			OriginalURLs:      append([]string(nil), img.OriginalURLs...),
			QualityName:       img.QualityLabel,
			Codec:             img.VideoCodec,
			DynamicRange:      img.DynamicRange,
			FPS:               img.FPS,
			Bitrate:           img.Bitrate,
			ExpectedSize:      img.ExpectedSize,
		})
	}
	var music *PlannedMusic
	if len(p.MusicURLs) > 0 {
		music = &PlannedMusic{
			PlayURLs: append([]string(nil), p.MusicURLs...),
		}
	}
	transport := p.Media
	if len(transport.AllowedDomains) == 0 {
		switch p.Site {
		case site.Douyin:
			transport = site.DouyinVODTransport("", false)
		case site.Weibo:
			transport = site.WeiboMediaTransport("", false)
		case site.X:
			transport = site.XMediaTransport("", false)
		}
	}
	var originCard *site.RichCardSummary
	if p.OriginCard != nil {
		cp := *p.OriginCard
		originCard = &cp
	}
	var outerCard *site.RichCardSummary
	if p.Card != nil {
		cp := *p.Card
		outerCard = &cp
	}
	var inReplyTo *site.ReplyTarget
	if p.InReplyTo != nil {
		cp := *p.InReplyTo
		inReplyTo = &cp
	}
	var originInReplyTo *site.ReplyTarget
	if p.OriginInReplyTo != nil {
		cp := *p.OriginInReplyTo
		originInReplyTo = &cp
	}
	var originOrigin *site.NestedOriginSummary
	if p.OriginOrigin != nil {
		cp := *p.OriginOrigin
		cp.Links = append([]site.TextLink(nil), cp.Links...)
		if cp.Card != nil {
			cc := *cp.Card
			cp.Card = &cc
		}
		if cp.InReplyTo != nil {
			ir := *cp.InReplyTo
			cp.InReplyTo = &ir
		}
		originOrigin = &cp
	}
	return WorkDownloadPlan{
		Site:                    p.Site,
		ItemKey:                 strings.TrimSpace(p.ItemKey),
		Kind:                    kind,
		TargetID:                p.TargetID,
		Title:                   p.Title,
		Desc:                    p.Desc,
		Links:                   append([]site.TextLink(nil), p.Links...),
		CanonicalURL:            canonicalURL,
		PubTs:                   p.PubTs,
		DurationSec:             p.DurationSec,
		AuthorUID:               p.AuthorUID,
		AuthorName:              p.AuthorName,
		AuthorFace:              p.AuthorFace,
		CoverURLs:               append([]string(nil), p.CoverURLs...),
		VideoURLs:               append([]string(nil), p.VideoURLs...),
		HLSURLs:                 append([]string(nil), p.HLSURLs...),
		AudioURLs:               append([]string(nil), p.AudioURLs...),
		AudioOnly:               p.AudioOnly,
		HLSOnly:                 hlsOnly,
		OriginalURLs:            append([]string(nil), p.OriginalURLs...),
		QualityName:             p.QualityLabel,
		Codec:                   p.VideoCodec,
		DynamicRange:            p.DynamicRange,
		Width:                   p.Width,
		Height:                  p.Height,
		FPS:                     p.FPS,
		Bitrate:                 p.Bitrate,
		ExpectedSize:            p.ExpectedSize,
		IsForward:               p.IsForward,
		IsQuote:                 p.IsQuote,
		IsFastRetweet:           p.IsFastRetweet,
		InReplyTo:               inReplyTo,
		OriginID:                p.OriginID,
		OriginMblogID:           p.OriginMblogID,
		OriginCanonicalURL:      p.OriginCanonicalURL,
		OriginAuthorUID:         p.OriginAuthorUID,
		OriginAuthorName:        p.OriginAuthorName,
		OriginAuthorFace:        p.OriginAuthorFace,
		OriginPubTs:             p.OriginPubTs,
		OriginText:              p.OriginText,
		OriginLinks:             append([]site.TextLink(nil), p.OriginLinks...),
		OriginVideoTitle:        p.OriginVideoTitle,
		OriginUnavailable:       p.OriginUnavailable,
		OriginUnavailableReason: p.OriginUnavailableReason,
		OriginCard:              originCard,
		OriginInReplyTo:         originInReplyTo,
		OriginOrigin:            originOrigin,
		Card:                    outerCard,
		VideoFromOrigin:         p.VideoFromOrigin,
		VideoFromNestedOrigin:   p.VideoFromNestedOrigin,
		VisibleType:             p.VisibleType,
		VisibleLabel:            p.VisibleLabel,
		Pages:                   pages,
		Music:                   music,
		Transport:               transport,
	}
}

func buildSiteItemLinks(links []site.TextLink, prev []library.ItemLink) []library.ItemLink {
	if len(links) == 0 {
		if len(prev) == 0 {
			return nil
		}
		return append([]library.ItemLink(nil), prev...)
	}
	out := make([]library.ItemLink, 0, len(links))
	for _, l := range links {
		lbl := strings.TrimSpace(l.Label)
		u := strings.TrimSpace(l.URL)
		if lbl == "" || u == "" {
			continue
		}
		out = append(out, library.ItemLink{
			Label: lbl,
			URL:   u,
		})
	}
	if len(out) == 0 {
		if len(prev) == 0 {
			return nil
		}
		return append([]library.ItemLink(nil), prev...)
	}
	return out
}

func buildSiteItemRichCard(card *site.RichCardSummary, prev *library.ItemRichCard) *library.ItemRichCard {
	if card == nil {
		if prev == nil {
			return nil
		}
		cp := *prev
		return &cp
	}
	out := &library.ItemRichCard{
		Kind:  strings.TrimSpace(card.Kind),
		Label: strings.TrimSpace(card.Label),
		Title: strings.TrimSpace(card.Title),
		Desc:  strings.TrimSpace(card.Desc),
		URL:   strings.TrimSpace(card.URL),
	}
	if out.Kind == "" && out.Label == "" && out.Title == "" && out.Desc == "" && out.URL == "" {
		return nil
	}
	return out
}

func summarizeMissingReasons(missing []library.MissingRecord) string {
	var reasons []string
	seen := make(map[string]bool, len(missing))
	for _, m := range missing {
		r := strings.TrimSpace(m.Reason)
		if r != "" && !seen[r] {
			seen[r] = true
			reasons = append(reasons, r)
		}
	}
	switch len(reasons) {
	case 0:
		return ""
	case 1:
		if len(missing) > 1 {
			return fmt.Sprintf("%s（共 %d 项未完成）", reasons[0], len(missing))
		}
		return reasons[0]
	default:
		return fmt.Sprintf("%s 等 %d 项未完成", reasons[0], len(missing))
	}
}

func classifyDownloadError(err error) string {
	if err == nil {
		return ""
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return site.ErrKindStorage
	}
	var encErr *EncryptedMediaError
	if errors.As(err, &encErr) {
		return site.ErrKindBlocked
	}
	var mp4Err *SingleMP4ValidationError
	if errors.As(err, &mp4Err) {
		return site.ErrKindSchemaChanged
	}
	var mp4ValErr *MP4ValidationError
	if errors.As(err, &mp4ValErr) {
		return site.ErrKindSchemaChanged
	}
	return site.KindOf(err)
}

func (m *Manager) reportSiteAutomaticError(ctx context.Context, siteStr string, err error) {
	if err == nil {
		return
	}
	switch id := site.ID(strings.ToLower(strings.TrimSpace(siteStr))); id {
	case site.Bilibili:
		if m.client != nil {
			m.client.ReportAutomaticError(ctx, err)
		}
	case site.Douyin, site.Weibo, site.X:
		if planner, ok := m.getWorkPlanner(id); ok {
			if rep, ok := planner.(SiteErrorReporter); ok {
				rep.ReportAutomaticError(ctx, err)
			}
		}
	}
}

func (m *Manager) makeSinglePlanRefresherForSite(ctx context.Context, siteID site.ID, targetID string, planner WorkPlanner) func() (WorkDownloadPlan, error) {
	var once sync.Once
	var cached WorkDownloadPlan
	var cachedErr error
	return func() (WorkDownloadPlan, error) {
		once.Do(func() {
			if planner == nil {
				cachedErr = &site.Error{Site: siteID, Kind: site.ErrKindUnavailable, Message: "无法刷新过期的媒体地址"}
				return
			}
			m.mu.Lock()
			opts := WorkPlanOptions{
				VideoQuality: m.dlSettings.VideoQuality,
				CodecOrder:   append([]string(nil), m.dlSettings.CodecOrder...),
			}
			m.mu.Unlock()
			cached, cachedErr = planner.PlanWorkDownload(ctx, targetID, opts)
		})
		return cached, cachedErr
	}
}

// makeFreshPlanRefresherForSite returns an uncached plan refresher for
// long-running HLS VOD downloads whose signed URLs may expire multiple times
// across multi-hour replays (isolated from cover/image sync.Once refreshers
// and bounded by HLSVODOptions.MaxRefreshes).
func (m *Manager) makeFreshPlanRefresherForSite(ctx context.Context, siteID site.ID, targetID string, planner WorkPlanner) func() (WorkDownloadPlan, error) {
	return func() (WorkDownloadPlan, error) {
		if planner == nil {
			return WorkDownloadPlan{}, &site.Error{Site: siteID, Kind: site.ErrKindUnavailable, Message: "无法刷新过期的媒体地址"}
		}
		m.mu.Lock()
		opts := WorkPlanOptions{
			VideoQuality: m.dlSettings.VideoQuality,
			CodecOrder:   append([]string(nil), m.dlSettings.CodecOrder...),
		}
		m.mu.Unlock()
		return planner.PlanWorkDownload(ctx, targetID, opts)
	}
}

// makeOnceURLRefresher shares one refreshed plan across a task's files while
// limiting each individual file to at most one URL refresh attempt.
func makeOnceURLRefresher(
	refreshPlan func() (WorkDownloadPlan, error),
	extract func(WorkDownloadPlan) ([]string, error),
) func() ([]string, error) {
	var used bool
	return func() ([]string, error) {
		if used {
			return nil, nil
		}
		used = true
		fresh, err := refreshPlan()
		if err != nil {
			return nil, err
		}
		return extract(fresh)
	}
}

func isSiteStopError(err error) bool {
	k := classifyDownloadError(err)
	return k == site.ErrKindRiskControl || k == site.ErrKindRateLimited || k == site.ErrKindAuthRequired
}

func fileOrPartExists(path string) bool {
	if _, err := os.Stat(path); err == nil {
		return true
	}
	if _, err := os.Stat(path + ".part"); err == nil {
		return true
	}
	return false
}

// Staging names of media that is downloaded first and checked or converted
// afterwards. They all end in ".part", so nothing that copies an item folder
// takes them for finished files (docs/design/remote.md §6.1).
const (
	stageSuffix = ".stage.part" // transcoded stream before it is checked
	origSuffix  = ".orig.part"  // untranscoded source before it is checked
	imgSuffix   = ".img.part"   // image before its type is known
	audSuffix   = ".aud.part"   // audio before its type is known
)

// stagingMarkers are the staging suffixes without the trailing ".part",
// with the names earlier builds used (kept so their downloads resume).
var stagingMarkers = []string{".stage", ".orig", ".img", ".aud", ".orig.raw", ".raw", ".imgtmp", ".audtmp"}

// trimStagingSuffixes maps a download or staging path back to its final name.
func trimStagingSuffixes(p string) string {
	p = strings.TrimSuffix(p, ".part")
	p = strings.TrimSuffix(p, ".part")
	for _, suf := range stagingMarkers {
		if strings.HasSuffix(p, suf) {
			return strings.TrimSuffix(p, suf)
		}
	}
	return p
}
