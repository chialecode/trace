package service

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/x"
)

const (
	xPostCacheMaxEntries = 512
	xPostCacheTTL        = 15 * time.Minute
)

type cachedXPostEntry struct {
	post       x.Post
	fromDetail bool
	capturedAt time.Time
}

// xPostPlanCache keeps recently fetched X posts strictly in memory so
// CacheXPost and full-cache queue runs can reuse list/detail payloads without
// issuing duplicate TweetDetail requests or persisting CDN URLs to disk.
type xPostPlanCache struct {
	mu      sync.Mutex
	entries map[string]cachedXPostEntry
	now     func() time.Time
}

func newXPostPlanCache(nowFn func() time.Time) *xPostPlanCache {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &xPostPlanCache{
		entries: make(map[string]cachedXPostEntry),
		now:     nowFn,
	}
}

func (c *xPostPlanCache) put(post *x.Post, fromDetail bool) {
	if c == nil || !canReuseXPostPlan(post, fromDetail) {
		return
	}
	id := strings.TrimSpace(post.ID)
	if id == "" {
		return
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.entries[id]; ok && existing.fromDetail && !fromDetail && now.Sub(existing.capturedAt) <= xPostCacheTTL {
		return
	}
	if len(c.entries) >= xPostCacheMaxEntries {
		c.evictExpiredLocked(now)
		for len(c.entries) >= xPostCacheMaxEntries {
			var oldestKey string
			var oldestAt time.Time
			for k, v := range c.entries {
				if oldestKey == "" || v.capturedAt.Before(oldestAt) {
					oldestKey, oldestAt = k, v.capturedAt
				}
			}
			if oldestKey == "" {
				break
			}
			delete(c.entries, oldestKey)
		}
	}
	c.entries[id] = cachedXPostEntry{
		post:       *post,
		fromDetail: fromDetail,
		capturedAt: now,
	}
}

func (c *xPostPlanCache) get(statusID string) (*x.Post, bool) {
	if c == nil {
		return nil, false
	}
	id := strings.TrimSpace(statusID)
	if id == "" {
		return nil, false
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entries[id]
	if !ok {
		return nil, false
	}
	if now.Sub(ent.capturedAt) > xPostCacheTTL {
		delete(c.entries, id)
		return nil, false
	}
	cp := ent.post
	return &cp, true
}

func (c *xPostPlanCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	clear(c.entries)
	c.mu.Unlock()
}

func (c *xPostPlanCache) evictExpiredLocked(now time.Time) {
	for k, v := range c.entries {
		if now.Sub(v.capturedAt) > xPostCacheTTL {
			delete(c.entries, k)
		}
	}
}

// canReuseXPostPlan reports whether an already-fetched X Post carries complete
// text, thread parts, and playable media URLs suitable for direct download
// planning without issuing an extra TweetDetail request.
func canReuseXPostPlan(post *x.Post, fromDetail bool) bool {
	if post == nil || strings.TrimSpace(post.ID) == "" || post.Unavailable {
		return false
	}
	if strings.TrimSpace(post.Author.RestID) == "" {
		return false
	}
	if post.IsPreviewDisplay {
		return false
	}
	// A quote named only by reference needs TweetDetail, which fetches its body.
	if post.HasUnresolvedQuote() {
		return false
	}
	// Degraded article stubs from timeline endpoints (direct, retweeted, or quoted)
	// need TweetDetail with withArticleRichContentState/withArticlePlainText to fetch full blocks.
	effArt, _ := post.EffectiveArticle()
	if effArt == nil && xPostHasDegradedArticleStub(post, 0) {
		return false
	}
	if effArt != nil && (!xArticleImagesComplete(effArt) || !xMediaListComplete(effArt.Videos)) {
		return false
	}
	// Self-reply threads seen on UserTweets need TweetDetail to stitch full parts.
	if !fromDetail && strings.TrimSpace(post.SelfThreadID) != "" && len(post.Thread) == 0 && len(post.ThreadAncestors) == 0 {
		return false
	}
	if post.IsRetweet && post.Retweeted == nil && !post.OriginUnavailable {
		return false
	}
	if post.IsQuote && post.Quoted == nil && !post.OriginUnavailable {
		return false
	}
	if post.Retweeted != nil && post.Retweeted.IsQuote && post.Retweeted.Quoted == nil && !post.Retweeted.OriginUnavailable {
		return false
	}
	if post.Quoted != nil && post.Quoted.IsQuote && post.Quoted.Quoted == nil && !post.Quoted.OriginUnavailable {
		return false
	}
	if !xMediaListComplete(post.Media) {
		return false
	}
	if post.Retweeted != nil && !post.Retweeted.Unavailable {
		if !xMediaListComplete(post.Retweeted.Media) {
			return false
		}
		if post.Retweeted.Quoted != nil && !post.Retweeted.Quoted.Unavailable && !xMediaListComplete(post.Retweeted.Quoted.Media) {
			return false
		}
	}
	if post.Quoted != nil && !post.Quoted.Unavailable && !xMediaListComplete(post.Quoted.Media) {
		return false
	}
	return true
}

func xPostHasDegradedArticleStub(p *x.Post, depth int) bool {
	if p == nil || depth > 3 {
		return false
	}
	if p.Card != nil && p.Card.Kind == x.CardKindArticle && (p.Article == nil || !p.Article.HasFullContent()) {
		return true
	}
	return xPostHasDegradedArticleStub(p.Retweeted, depth+1) || xPostHasDegradedArticleStub(p.Quoted, depth+1)
}

func xArticleImagesComplete(art *x.Article) bool {
	if art == nil {
		return true
	}
	if art.Cover != nil && strings.TrimSpace(art.Cover.ImageURL) == "" && strings.TrimSpace(art.Cover.PublicPreviewURL) == "" {
		return false
	}
	for _, blk := range art.Blocks {
		if blk.Image != nil && strings.TrimSpace(blk.Image.ImageURL) == "" && strings.TrimSpace(blk.Image.PublicPreviewURL) == "" {
			return false
		}
	}
	return true
}

func xMediaListComplete(items []x.MediaItem) bool {
	for _, m := range items {
		if m.Unavailable {
			continue
		}
		switch m.Kind {
		case x.MediaKindPhoto:
			if strings.TrimSpace(m.ImageURL) == "" && strings.TrimSpace(m.PublicPreviewURL) == "" {
				return false
			}
		case x.MediaKindGIF:
			if !m.HLSOnly && strings.TrimSpace(m.VideoURL) == "" {
				return false
			}
		case x.MediaKindVideo:
			if !m.HLSOnly && strings.TrimSpace(m.VideoURL) == "" {
				return false
			}
		}
	}
	return true
}

type xWorkPlanner struct {
	backend *Backend
}

func (p *xWorkPlanner) SiteID() site.ID {
	return site.X
}

func (p *xWorkPlanner) RequireAuth(_ string) error {
	return p.backend.requireSiteLogin(site.X)
}

func (p *xWorkPlanner) ReportAutomaticError(ctx context.Context, err error) {
	if p.backend != nil && p.backend.x != nil {
		p.backend.x.ReportAutomaticError(ctx, err)
	}
}

// PlanWorkDownload always fetches a fresh GraphQL TweetDetail payload so CDN
// 403/404/410 refreshes in internal/download/x_plan.go obtain fresh URLs.
func (p *xWorkPlanner) PlanWorkDownload(ctx context.Context, targetID string, _ download.WorkPlanOptions) (download.WorkDownloadPlan, error) {
	if err := p.backend.requireSiteLogin(site.X); err != nil {
		return download.WorkDownloadPlan{}, err
	}
	cleanTarget := strings.TrimSpace(targetID)
	if cleanTarget == "" {
		return download.WorkDownloadPlan{}, &site.Error{
			Site:    site.X,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的 X 帖子编号",
		}
	}
	post, err := p.backend.x.GetPost(ctx, cleanTarget)
	if err != nil {
		return download.WorkDownloadPlan{}, err
	}
	plan, err := p.backend.buildXWorkPlanFromPost(post)
	if err != nil {
		return download.WorkDownloadPlan{}, err
	}
	plan.ConflictResolution = download.ConflictResolutionFromContext(ctx)
	return plan, nil
}

func xEditMetadata(post *x.Post) (editCount int, editTs int64) {
	if post == nil {
		return 0, 0
	}
	if len(post.EditTweetIDs) > 1 {
		editCount = len(post.EditTweetIDs) - 1
		latest := strings.TrimSpace(post.EditTweetIDs[len(post.EditTweetIDs)-1])
		if latest != "" && latest != strings.TrimSpace(post.ID) {
			if sf, err := strconv.ParseUint(latest, 10, 64); err == nil && sf > (1<<40) {
				editTs = int64(((sf >> 22) + 1288834974657) / 1000)
			}
		}
	} else if post.IsEdited {
		editCount = 1
	}
	return editCount, editTs
}

func (b *Backend) buildXWorkPlanFromPost(post *x.Post) (download.WorkDownloadPlan, error) {
	if b == nil || b.xAdapter == nil {
		return download.WorkDownloadPlan{}, &site.Error{
			Site:    site.X,
			Kind:    site.ErrKindUnavailable,
			Message: "X 适配器尚未初始化",
		}
	}
	b.rememberXPostAvatars(post)
	return buildXWorkPlanWithAdapter(b.xAdapter, post)
}

func buildXWorkPlanWithAdapter(adapter *x.Adapter, post *x.Post) (download.WorkDownloadPlan, error) {
	if adapter == nil {
		return download.WorkDownloadPlan{}, &site.Error{
			Site:    site.X,
			Kind:    site.ErrKindUnavailable,
			Message: "X 适配器尚未初始化",
		}
	}
	sitePlan, err := adapter.PlanDownloadFromPost(post)
	if err != nil {
		return download.WorkDownloadPlan{}, err
	}
	plan := download.WorkDownloadPlanFromSite(sitePlan)
	plan.AuthorUniqueID = strings.TrimSpace(post.Author.ScreenName)
	plan.EditCount, plan.EditTs = xEditMetadata(post)

	var originPost *x.Post
	if post.IsRetweet && post.Retweeted != nil {
		originPost = post.Retweeted
	} else if post.IsQuote && post.Quoted != nil {
		originPost = post.Quoted
	}
	if originPost != nil {
		plan.OriginAuthorUniqueID = strings.TrimSpace(originPost.Author.ScreenName)
	}

	mediaItems, singleVideo, _ := post.EffectiveMediaWithOrigin()
	hasThreadParts := len(post.ThreadAncestors) > 0 || len(post.Thread) > 0
	hasThreadExtraMedia := false
	for i := range post.ThreadAncestors {
		if len(collectXThreadPartMedia(&post.ThreadAncestors[i])) > 0 {
			hasThreadExtraMedia = true
			break
		}
	}
	if !hasThreadExtraMedia {
		for i := range post.Thread {
			if len(collectXThreadPartMedia(&post.Thread[i])) > 0 {
				hasThreadExtraMedia = true
				break
			}
		}
	}

	switch {
	case singleVideo != nil && !hasThreadExtraMedia:
		plan.AvailableGears = collectXVideoGears(singleVideo)
		if plan.VideoGear == "" {
			plan.VideoGear = firstNonEmpty(plan.QualityName, formatXMediaQualityLabel(singleVideo.Width, singleVideo.Height, singleVideo.VideoBitrate))
		}
		if mk := library.SanitizeMediaToken(singleVideo.MediaKey); mk != "" {
			plan.MediaID = mk
			plan.AssetIDs = []string{mk}
		}
	case singleVideo != nil && hasThreadExtraMedia:
		// Convert focal single video into a page so thread media can download in order.
		plan.Kind = "dynamic"
		plan.Pages = []download.PlannedNotePage{buildXPlannedPageFromMedia(*singleVideo, 1)}
		plan.VideoURLs = nil
	case len(mediaItems) == 1 && mediaItems[0].Kind == x.MediaKindVideo && !mediaItems[0].GIF && mediaItems[0].HLSOnly && !hasThreadExtraMedia:
		// Single HLS-only video routes through executeXSingleVideoTask (downloading via pure-Go HLS VOD when HLSURL is present).
		plan.HLSOnly = true
		if hlsURL := strings.TrimSpace(mediaItems[0].HLSURL); hlsURL != "" {
			plan.HLSURLs = []string{hlsURL}
		}
		plan.VideoFromOrigin = mediaItems[0].FromOrigin
		plan.VideoFromNestedOrigin = mediaItems[0].FromNestedOrigin
		plan.Pages = nil
		plan.VideoURLs = nil
		if mk := library.SanitizeMediaToken(mediaItems[0].MediaKey); mk != "" {
			plan.MediaID = mk
			plan.AssetIDs = []string{mk}
		}
		if len(plan.HLSURLs) == 0 && plan.DowngradeHint == "" {
			plan.DowngradeHint = firstNonEmpty(mediaItems[0].HLSOnlyNotice, x.HLSOnlyNoticeText)
		}
	default:
		for i := 0; i < len(plan.Pages) && i < len(mediaItems); i++ {
			m := mediaItems[i]
			plan.Pages[i].MediaID = library.SanitizeMediaToken(m.MediaKey)
			if m.GIF || m.Kind == x.MediaKindGIF {
				plan.Pages[i].Kind = "gif"
			}
			if m.HLSOnly {
				plan.Pages[i].HLSOnly = true
				plan.Pages[i].VideoURLs = nil
				if hlsURL := strings.TrimSpace(m.HLSURL); hlsURL != "" {
					plan.Pages[i].HLSURLs = []string{hlsURL}
				}
			}
		}
	}

	if hasThreadParts {
		focalPages := append([]download.PlannedNotePage(nil), plan.Pages...)
		var combinedPages []download.PlannedNotePage
		threadParts := make([]download.PlannedThreadPart, 0, len(post.ThreadAncestors)+1+len(post.Thread))

		appendThreadPost := func(tp *x.Post, pages []download.PlannedNotePage, isFocal bool) {
			if tp == nil {
				return
			}
			var idxs []int
			for _, pg := range pages {
				pg.Index = len(combinedPages) + 1
				combinedPages = append(combinedPages, pg)
				idxs = append(idxs, pg.Index)
				if len(plan.CoverURLs) == 0 && len(pg.ImageURLs) > 0 {
					plan.CoverURLs = []string{pg.ImageURLs[0]}
				}
			}
			var partOrigin *download.PlannedOrigin
			if !isFocal {
				partOrigin = buildXPlannedThreadOrigin(tp)
			}
			threadParts = append(threadParts, download.PlannedThreadPart{
				ID:           strings.TrimSpace(tp.ID),
				PubTs:        tp.CreatedAt,
				Text:         strings.TrimSpace(tp.Text),
				Links:        x.BuildPostLinks(tp),
				MediaIndexes: idxs,
				Origin:       partOrigin,
			})
		}

		for i := range post.ThreadAncestors {
			a := &post.ThreadAncestors[i]
			aMedia := collectXThreadPartMedia(a)
			aPages := make([]download.PlannedNotePage, 0, len(aMedia))
			for j, m := range aMedia {
				aPages = append(aPages, buildXPlannedPageFromMedia(m, j+1))
			}
			appendThreadPost(a, aPages, false)
		}

		appendThreadPost(post, focalPages, true)

		for i := range post.Thread {
			r := &post.Thread[i]
			rMedia := collectXThreadPartMedia(r)
			rPages := make([]download.PlannedNotePage, 0, len(rMedia))
			for j, m := range rMedia {
				rPages = append(rPages, buildXPlannedPageFromMedia(m, j+1))
			}
			appendThreadPost(r, rPages, false)
		}

		plan.Thread = threadParts
		if len(combinedPages) > 0 {
			plan.Pages = combinedPages
		}
	}

	if effArt, artFromOrigin := post.EffectiveArticle(); effArt != nil {
		plan.Article = buildXPlannedArticle(effArt)
		if !artFromOrigin {
			if t := strings.TrimSpace(effArt.Title); t != "" {
				plan.Title = t
			}
			if plain := strings.TrimSpace(effArt.FullPlainText()); plain != "" {
				plan.Desc = plain
			}
		} else if post.IsRetweet {
			if t := strings.TrimSpace(effArt.Title); t != "" && strings.TrimSpace(plan.Title) == "" {
				plan.Title = t
			}
		}
		if len(plan.CoverURLs) == 0 && plan.Article != nil && len(plan.Article.CoverURLs) > 0 {
			plan.CoverURLs = append([]string(nil), plan.Article.CoverURLs...)
		}
	}

	if len(plan.Pages) > 0 {
		var assetIDs []string
		for _, pg := range plan.Pages {
			if pg.MediaID != "" {
				assetIDs = append(assetIDs, pg.MediaID)
			}
		}
		if len(assetIDs) > 0 {
			plan.AssetIDs = assetIDs
		}
	}
	if len(plan.AssetIDs) == 0 && plan.Article != nil {
		var assetIDs []string
		for _, blk := range plan.Article.Blocks {
			if tok := library.SanitizeMediaToken(blk.MediaID); tok != "" {
				assetIDs = append(assetIDs, tok)
			}
		}
		if len(assetIDs) > 0 {
			plan.AssetIDs = assetIDs
		}
	}

	return plan, nil
}

func collectXArticleImageURLs(img *x.ArticleImage) []string {
	if img == nil {
		return nil
	}
	var out []string
	seen := make(map[string]bool, 3)
	for _, raw := range []string{img.ImageURL, img.FallbackURL, img.PublicPreviewURL} {
		s := strings.TrimSpace(raw)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func buildXPlannedArticle(art *x.Article) *download.PlannedArticle {
	if art == nil || !art.HasFullContent() {
		return nil
	}
	planned := &download.PlannedArticle{
		Title:     strings.TrimSpace(art.Title),
		PlainText: strings.TrimSpace(art.FullPlainText()),
	}
	if art.Cover != nil {
		planned.CoverURLs = collectXArticleImageURLs(art.Cover)
		planned.CoverWidth = art.Cover.Width
		planned.CoverHeight = art.Cover.Height
	}
	if len(art.Blocks) > 0 {
		planned.Blocks = make([]download.PlannedArticleBlock, 0, len(art.Blocks))
		for _, blk := range art.Blocks {
			pb := download.PlannedArticleBlock{
				Type:    blk.Type,
				Text:    strings.TrimSpace(blk.Text),
				TweetID: strings.TrimSpace(blk.TweetID),
			}
			if len(blk.Links) > 0 {
				pb.Links = make([]site.TextLink, 0, len(blk.Links))
				for _, l := range blk.Links {
					if u := x.SafePublicWebURL(l.URL); u != "" {
						pb.Links = append(pb.Links, site.TextLink{
							Label: strings.TrimSpace(l.Label),
							URL:   u,
						})
					}
				}
			}
			if blk.Image != nil {
				pb.ImageURLs = collectXArticleImageURLs(blk.Image)
				pb.Width = blk.Image.Width
				pb.Height = blk.Image.Height
				pb.MediaID = library.SanitizeMediaToken(firstNonEmpty(blk.Image.MediaID, blk.Image.MediaKey))
			}
			// Embedded article videos/GIFs are downloaded via plan.Pages (NotePages); skip
			// pure video-only or empty atomic blocks so PlannedArticle.Blocks matches persisted
			// library.SanitizeItemArticle and never shifts subsequent block slots.
			if len(pb.ImageURLs) == 0 && pb.Text == "" && len(pb.Links) == 0 && pb.TweetID == "" {
				continue
			}
			planned.Blocks = append(planned.Blocks, pb)
		}
	}
	return planned
}

func isXQuoteUpdateSnapshot(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	var snap struct {
		IsRetweet bool `json:"isRetweet"`
		IsQuote   bool `json:"isQuote"`
	}
	if err := json.Unmarshal([]byte(trimmed), &snap); err != nil {
		return false
	}
	return snap.IsQuote && !snap.IsRetweet
}

func buildXPlannedThreadOrigin(tp *x.Post) *download.PlannedOrigin {
	if tp == nil {
		return nil
	}
	if tp.Quoted != nil {
		q := tp.Quoted
		var card *site.RichCardSummary
		if q.Card != nil {
			card = &site.RichCardSummary{
				Kind:  strings.TrimSpace(q.Card.Kind),
				Label: strings.TrimSpace(q.Card.Label),
				Title: strings.TrimSpace(q.Card.Title),
				Desc:  strings.TrimSpace(q.Card.Desc),
				URL:   x.SafePublicWebURL(q.Card.URL),
			}
		}
		return &download.PlannedOrigin{
			Site:              site.X,
			ID:                strings.TrimSpace(q.ID),
			CanonicalURL:      x.SafePublicWebURL(q.CanonicalURL),
			AuthorUID:         strings.TrimSpace(q.Author.RestID),
			AuthorUniqueID:    strings.TrimSpace(q.Author.ScreenName),
			AuthorName:        firstNonEmpty(strings.TrimSpace(q.Author.Name), strings.TrimSpace(q.Author.ScreenName), strings.TrimSpace(q.Author.RestID)),
			AuthorFace:        x.SafePublicImageURL(q.Author.AvatarURL),
			PubTs:             q.CreatedAt,
			Text:              strings.TrimSpace(q.FullThreadText()),
			Links:             x.BuildPostLinks(q),
			Card:              card,
			InReplyTo:         x.BuildPostReplyTarget(q),
			Origin:            x.BuildNestedOriginSummary(q),
			Unavailable:       q.Unavailable || tp.OriginUnavailable,
			UnavailableReason: firstNonEmpty(tp.OriginUnavailableReason, q.UnavailableReason),
		}
	}
	if ref := tp.QuotedRef; ref != nil {
		return &download.PlannedOrigin{
			Site:           site.X,
			ID:             ref.ID,
			CanonicalURL:   x.SafePublicWebURL(ref.URL),
			AuthorUniqueID: ref.ScreenName,
		}
	}
	if tp.IsQuote && tp.OriginUnavailable {
		return &download.PlannedOrigin{
			Site:              site.X,
			Unavailable:       true,
			UnavailableReason: strings.TrimSpace(tp.OriginUnavailableReason),
		}
	}
	return nil
}

func collectXThreadPartMedia(tp *x.Post) []x.MediaItem {
	if tp == nil {
		return nil
	}
	var out []x.MediaItem
	seenKeys := make(map[string]bool)
	appendItems := func(src []x.MediaItem, fromOrigin bool) {
		for _, m := range src {
			if mk := strings.TrimSpace(m.MediaKey); mk != "" {
				if seenKeys[mk] {
					continue
				}
				seenKeys[mk] = true
			}
			cp := m
			cp.FromOrigin = fromOrigin
			out = append(out, cp)
		}
	}
	appendItems(tp.Media, false)
	if tp.Quoted != nil && !tp.Quoted.Unavailable && len(tp.Quoted.Media) > 0 {
		appendItems(tp.Quoted.Media, true)
	}
	return out
}

func buildXPlannedPageFromMedia(m x.MediaItem, index int) download.PlannedNotePage {
	kind := "image"
	codec := ""
	switch {
	case m.GIF || m.Kind == x.MediaKindGIF:
		kind = "gif"
		if m.HLSOnly {
			codec = "hls"
		} else {
			codec = firstNonEmpty(m.VideoCodec, x.ParseVideoCodecFromURL(m.VideoURL))
		}
	case m.Kind == x.MediaKindVideo:
		kind = "video"
		if m.HLSOnly {
			codec = "hls"
		} else {
			codec = firstNonEmpty(m.VideoCodec, x.ParseVideoCodecFromURL(m.VideoURL))
		}
	}
	var imgURLs []string
	seenImg := make(map[string]bool, 3)
	addImg := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw != "" && !seenImg[raw] {
			seenImg[raw] = true
			imgURLs = append(imgURLs, raw)
		}
	}
	addImg(m.ImageURL)
	for _, fb := range m.FallbackImageURLs {
		addImg(fb)
	}
	addImg(m.PublicPreviewURL)

	var vidURLs []string
	var hlsURLs []string
	// Mirror contract: only include the single top progressive MP4 URL.
	if !m.HLSOnly && strings.TrimSpace(m.VideoURL) != "" {
		vidURLs = []string{strings.TrimSpace(m.VideoURL)}
	} else if m.HLSOnly && strings.TrimSpace(m.HLSURL) != "" {
		hlsURLs = []string{strings.TrimSpace(m.HLSURL)}
	}
	return download.PlannedNotePage{
		Index:             index,
		Kind:              kind,
		MediaID:           library.SanitizeMediaToken(m.MediaKey),
		FromOrigin:        m.FromOrigin,
		FromNestedOrigin:  m.FromNestedOrigin,
		OriginalSize:      m.OriginalSize,
		HLSOnly:           m.HLSOnly,
		UnavailableReason: m.UnavailableReason,
		ImageURLs:         imgURLs,
		VideoURLs:         vidURLs,
		HLSURLs:           hlsURLs,
		Width:             m.Width,
		Height:            m.Height,
		DurationSec:       m.DurationSec,
		Codec:             codec,
		QualityName:       formatXMediaQualityLabel(m.Width, m.Height, m.VideoBitrate),
		Bitrate:           m.VideoBitrate,
	}
}

func collectXVideoGears(video *x.MediaItem) []string {
	if video == nil || len(video.Variants) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(video.Variants))
	out := make([]string, 0, len(video.Variants))
	for _, v := range video.Variants {
		if !strings.EqualFold(strings.TrimSpace(v.ContentType), "video/mp4") {
			continue
		}
		label := formatXMediaQualityLabel(v.Width, v.Height, v.Bitrate)
		if label != "" && !seen[label] {
			seen[label] = true
			out = append(out, label)
		}
	}
	return out
}
