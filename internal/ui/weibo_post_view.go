package ui

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

func (a *App) cacheWeiboPostNow(mid string, via *library.ItemVia) {
	mid = strings.TrimSpace(mid)
	if mid == "" {
		return
	}
	backend := a.backend
	var viaCopy *library.ItemVia
	if via != nil {
		cp := *via
		viaCopy = &cp
	}
	requestGuarded(a, "cache-weibo-post:"+mid, nil, func(ctx context.Context) (struct{}, error) {
		_, err := backend.CacheWeiboPost(ctx, mid, viaCopy)
		return struct{}{}, err
	}, func(struct{}) {
		a.notifyInfo("已加入缓存队列：" + mid)
		a.RefreshData()
	}, func(err error) {
		a.showError(err)
		a.RefreshData()
	})
}

func (a *App) cacheWeiboVideoNow(oid string) {
	oid = strings.TrimSpace(oid)
	if oid == "" {
		return
	}
	backend := a.backend
	requestGuarded(a, "cache-weibo-video:"+oid, nil, func(ctx context.Context) (struct{}, error) {
		_, err := backend.CacheWeiboVideo(ctx, oid)
		return struct{}{}, err
	}, func(struct{}) {
		a.notifyInfo("已加入缓存队列：" + oid)
		a.RefreshData()
	}, func(err error) {
		a.showError(err)
		a.RefreshData()
	})
}

func formatWeiboVideoSpec(v *service.WeiboVideoDTO) string {
	if v == nil {
		return ""
	}
	var parts []string
	if q := firstNonEmptyStrUI(v.QualityLabel, v.QualityDesc); q != "" {
		parts = append(parts, q)
	} else if v.Width > 0 && v.Height > 0 {
		parts = append(parts, fmt.Sprintf("%dx%d", v.Width, v.Height))
	}
	if codec := strings.ToUpper(strings.TrimSpace(v.Codec)); codec != "" {
		switch codec {
		case "H264", "AVC1":
			codec = "AVC"
		case "H265", "HEV1", "HVC1":
			codec = "HEVC"
		}
		parts = append(parts, codec)
	}
	if v.FPS > 0 {
		parts = append(parts, fmt.Sprintf("%dfps", v.FPS))
	}
	return strings.Join(parts, " · ")
}

func isWeiboGIFURL(u string) bool {
	lower := strings.ToLower(strings.TrimSpace(u))
	if q := strings.IndexByte(lower, '?'); q >= 0 {
		lower = lower[:q]
	}
	return strings.HasSuffix(lower, ".gif")
}

func libraryRichCardToWeiboDTO(card *library.ItemRichCard) *service.WeiboRichCardDTO {
	if card == nil {
		return nil
	}
	if strings.TrimSpace(card.Kind) == "" && strings.TrimSpace(card.Label) == "" &&
		strings.TrimSpace(card.Title) == "" && strings.TrimSpace(card.Desc) == "" &&
		strings.TrimSpace(card.URL) == "" {
		return nil
	}
	return &service.WeiboRichCardDTO{
		Kind:  card.Kind,
		Label: card.Label,
		Title: card.Title,
		Desc:  card.Desc,
		URL:   card.URL,
	}
}

func isGenericWeiboRetweetText(s string) bool {
	switch strings.TrimSpace(s) {
	case "", "转发微博", "快转微博", "转发动态", "Repost", "repost":
		return true
	}
	return false
}

type mediaOriginScope int

const (
	mediaScopeOuter mediaOriginScope = iota
	mediaScopeOrigin
	mediaScopeNestedOrigin
)

func itemHasRenderableNestedOrigin(item *library.ItemMetadata) bool {
	return item != nil &&
		item.Origin != nil && !item.Origin.Unavailable &&
		item.Origin.Origin != nil && !item.Origin.Origin.Unavailable
}

func effectiveMediaScope(item *library.ItemMetadata, fromOrigin, fromNestedOrigin bool) mediaOriginScope {
	if fromNestedOrigin {
		if itemHasRenderableNestedOrigin(item) {
			return mediaScopeNestedOrigin
		}
		if item != nil && item.Origin != nil && !item.Origin.Unavailable {
			return mediaScopeOrigin
		}
		return mediaScopeOuter
	}
	if fromOrigin {
		return mediaScopeOrigin
	}
	return mediaScopeOuter
}

func notePageVideoPaths(item *library.ItemMetadata) map[string]bool {
	if item == nil || len(item.NotePages) == 0 {
		return nil
	}
	var out map[string]bool
	for _, p := range item.NotePages {
		if v := strings.TrimSpace(p.Video); v != "" {
			if out == nil {
				out = make(map[string]bool)
			}
			out[v] = true
		}
	}
	return out
}

func hasAnyFromOriginFlag(item *library.ItemMetadata) bool {
	if item == nil {
		return false
	}
	if item.Origin != nil && item.Origin.VideoFromOrigin {
		return true
	}
	for _, p := range item.NotePages {
		if p.FromOrigin || p.FromNestedOrigin {
			return true
		}
	}
	for _, m := range item.Media {
		if m.FromOrigin || m.FromNestedOrigin {
			return true
		}
	}
	return false
}

func hasVideoNotePage(pages []douyinNoteRenderPage) bool {
	for _, pg := range pages {
		if pg.Kind == "video" {
			return true
		}
	}
	return false
}

func itemVideoBelongsToNestedOrigin(item *library.ItemMetadata) bool {
	if !itemHasRenderableNestedOrigin(item) {
		return false
	}
	noteVideos := notePageVideoPaths(item)
	var hasNestedVid, hasOtherVid bool
	for _, m := range item.Media {
		if m.Role == "video" && m.Path != "" && !noteVideos[strings.TrimSpace(m.Path)] {
			if m.FromNestedOrigin {
				hasNestedVid = true
			} else {
				hasOtherVid = true
			}
		}
	}
	return hasNestedVid && !hasOtherVid
}

func itemVideoBelongsToOrigin(item *library.ItemMetadata) bool {
	if item == nil || item.Origin == nil || item.Origin.Unavailable {
		return false
	}
	if item.Origin.VideoFromOrigin {
		return true
	}
	var hasOuterVid, hasOrigVid bool
	for _, m := range item.Media {
		if m.Role == "video" && m.Path != "" {
			if m.FromOrigin || m.FromNestedOrigin {
				hasOrigVid = true
			} else {
				hasOuterVid = true
			}
		}
	}
	if hasOrigVid && !hasOuterVid {
		return true
	}
	if !hasAnyFromOriginFlag(item) && isGenericWeiboRetweetText(item.Text) && itemHasVideoRole(*item) {
		return true
	}
	return false
}

func cachedItemHasVideoForScope(cached *library.ItemMetadata, fromOrigin bool, hasOtherSideVideo bool) (hasVideo bool, relCover string, duration int, videoRel string) {
	scope := mediaScopeOuter
	if fromOrigin {
		scope = mediaScopeOrigin
	}
	return cachedItemHasVideoForOriginScope(cached, scope, hasOtherSideVideo)
}

func cachedItemHasVideoForOriginScope(cached *library.ItemMetadata, scope mediaOriginScope, hasOtherSideVideo bool) (hasVideo bool, relCover string, duration int, videoRel string) {
	if cached == nil {
		return false, "", 0, ""
	}
	var anyVideo, scopedVideo bool
	var anyVideoRel, scopedVideoRel string
	var anyVideoDur, scopedVideoDur int
	var anyCover, scopedCover string
	for _, m := range cached.Media {
		mScope := effectiveMediaScope(cached, m.FromOrigin, m.FromNestedOrigin)
		if m.Role == "cover" && m.Path != "" {
			if anyCover == "" {
				anyCover = m.Path
			}
			if mScope == scope && scopedCover == "" {
				scopedCover = m.Path
			}
		}
		if m.Role == "video" && m.Path != "" {
			anyVideo = true
			if anyVideoRel == "" {
				anyVideoRel = m.Path
			}
			if anyVideoDur == 0 && m.Duration > 0 {
				anyVideoDur = m.Duration
			}
			if mScope == scope {
				scopedVideo = true
				if scopedVideoRel == "" {
					scopedVideoRel = m.Path
				}
				if scopedVideoDur == 0 && m.Duration > 0 {
					scopedVideoDur = m.Duration
				}
			}
		}
	}
	relCover = scopedCover
	if scope != mediaScopeNestedOrigin {
		relCover = firstNonEmptyStrUI(scopedCover, anyCover)
	}
	pickDur := func(d int) int {
		if d > 0 {
			return d
		}
		return cached.Duration
	}
	if scopedVideo {
		return true, firstNonEmptyStrUI(scopedCover, anyCover), pickDur(scopedVideoDur), scopedVideoRel
	}
	if scope == mediaScopeNestedOrigin {
		return false, "", 0, ""
	}
	if scope == mediaScopeOrigin && cached.Origin != nil && cached.Origin.VideoFromOrigin && anyVideo && !itemVideoBelongsToNestedOrigin(cached) {
		return true, relCover, pickDur(anyVideoDur), anyVideoRel
	}
	if anyVideo && !hasOtherSideVideo {
		if scope == mediaScopeOrigin && cached.Origin != nil && !cached.Origin.Unavailable && !hasAnyFromOriginFlag(cached) {
			return true, relCover, pickDur(anyVideoDur), anyVideoRel
		}
		if scope == mediaScopeOuter && (cached.Origin == nil || !cached.Origin.VideoFromOrigin) && !itemVideoBelongsToNestedOrigin(cached) {
			return true, relCover, pickDur(anyVideoDur), anyVideoRel
		}
	}
	return false, relCover, 0, ""
}

func splitLibraryMediaImagesByOrigin(item *library.ItemMetadata) (outer []PostImage, origin []PostImage) {
	outer, origin, nested := splitLibraryMediaImagesByOrigin3(item)
	if len(nested) > 0 {
		origin = append(origin, nested...)
	}
	return outer, origin
}

func splitLibraryMediaImagesByOrigin3(item *library.ItemMetadata) (outer []PostImage, origin []PostImage, nested []PostImage) {
	if item == nil {
		return nil, nil, nil
	}
	hasTagged := hasAnyFromOriginFlag(item)
	legacyOrigin := !hasTagged && item.Origin != nil && !item.Origin.Unavailable && isGenericWeiboRetweetText(item.Text)
	for _, m := range item.Media {
		if m.Role != "image" {
			continue
		}
		img := PostImage{
			RelPath: m.Path,
			Width:   m.Width,
			Height:  m.Height,
			Live:    m.Motion != "",
			IsGIF:   m.GIF || strings.HasSuffix(strings.ToLower(m.Path), ".gif"),
		}
		switch {
		case m.FromNestedOrigin:
			if itemHasRenderableNestedOrigin(item) {
				nested = append(nested, img)
			} else if item.Origin != nil && !item.Origin.Unavailable {
				origin = append(origin, img)
			} else {
				outer = append(outer, img)
			}
		case m.FromOrigin || legacyOrigin:
			origin = append(origin, img)
		default:
			outer = append(outer, img)
		}
	}
	return outer, origin, nested
}

func weiboMediaFallbackURLs(it service.WeiboMediaItemDTO, primary string) []string {
	primary = strings.TrimSpace(primary)
	var out []string
	seen := map[string]bool{}
	if primary != "" {
		seen[primary] = true
	}
	add := func(u string) {
		u = strings.TrimSpace(u)
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	for _, fb := range it.FallbackURLs {
		add(fb)
	}
	add(it.PublicPreviewURL)
	return out
}

func weiboMediaItemsToRenderPages(items []service.WeiboMediaItemDTO, offline bool) []douyinNoteRenderPage {
	if len(items) == 0 {
		return nil
	}
	out := make([]douyinNoteRenderPage, 0, len(items))
	for i, it := range items {
		idx := it.Index
		if idx <= 0 {
			idx = i + 1
		}
		kind := strings.ToLower(strings.TrimSpace(it.Kind))
		isGIF := kind == "gif" || isWeiboGIFURL(it.ImageURL)
		switch kind {
		case "live_photo", "livephoto", "motion":
			kind = "live_photo"
		case "video":
			kind = "video"
		default:
			kind = "image"
		}
		pg := douyinNoteRenderPage{
			Index:       idx,
			Kind:        kind,
			IsGIF:       isGIF,
			Width:       it.Width,
			Height:      it.Height,
			DurationSec: it.DurationSec,
		}
		if !offline {
			pg.ImageURL = firstNonEmptyStrUI(it.ImageURL, it.PublicPreviewURL)
			pg.FallbackImageURLs = weiboMediaFallbackURLs(it, pg.ImageURL)
			if kind == "live_photo" {
				pg.MotionURL = it.MotionURL
			} else if kind == "video" {
				pg.VideoURL = it.MotionURL
			}
		}
		out = append(out, pg)
	}
	return out
}

func weiboMediaToNotePages(items []service.WeiboMediaItemDTO, cached *library.ItemMetadata, offline bool) []douyinNoteRenderPage {
	return weiboMediaToNotePagesScoped(items, cached, false, len(items), offline)
}

// weiboMediaToNotePagesScoped builds render pages for either outer (fromOrigin=false)
// or origin (fromOrigin=true) media, resolving locally cached files from the outer
// cached item via FromOrigin tags (with outerImageCount / legacy fallback).
func weiboMediaToNotePagesScoped(items []service.WeiboMediaItemDTO, cached *library.ItemMetadata, fromOrigin bool, outerImageCount int, offline bool) []douyinNoteRenderPage {
	scope := mediaScopeOuter
	if fromOrigin {
		scope = mediaScopeOrigin
	}
	return weiboMediaToNotePagesForOriginScope(items, cached, scope, outerImageCount, offline)
}

// weiboMediaToNotePagesForOriginScope builds render pages for outer, middle origin,
// or nested origin (depth-1) media, resolving locally cached files via FromOrigin
// and FromNestedOrigin tags while keeping full legacy compatibility.
func weiboMediaToNotePagesForOriginScope(items []service.WeiboMediaItemDTO, cached *library.ItemMetadata, scope mediaOriginScope, outerImageCount int, offline bool) []douyinNoteRenderPage {
	fromOrigin := scope == mediaScopeOrigin
	if cached != nil && len(cached.NotePages) > 0 {
		var outerRecs, origRecs, nestedRecs []library.NotePageRecord
		hasTagged := false
		for _, rec := range cached.NotePages {
			if rec.FromOrigin || rec.FromNestedOrigin {
				hasTagged = true
				break
			}
		}
		if hasTagged {
			for _, rec := range cached.NotePages {
				switch effectiveMediaScope(cached, rec.FromOrigin, rec.FromNestedOrigin) {
				case mediaScopeNestedOrigin:
					nestedRecs = append(nestedRecs, rec)
				case mediaScopeOrigin:
					origRecs = append(origRecs, rec)
				default:
					outerRecs = append(outerRecs, rec)
				}
			}
		} else if !offline && scope != mediaScopeNestedOrigin && (fromOrigin || outerImageCount < len(cached.NotePages)) {
			splitAt := min(max(0, outerImageCount), len(cached.NotePages))
			outerRecs = cached.NotePages[:splitAt]
			origRecs = cached.NotePages[splitAt:]
		} else if offline && cached.Origin != nil && !cached.Origin.Unavailable && isGenericWeiboRetweetText(cached.Text) {
			origRecs = cached.NotePages
		} else {
			outerRecs = cached.NotePages
		}

		var recs []library.NotePageRecord
		switch scope {
		case mediaScopeNestedOrigin:
			recs = nestedRecs
		case mediaScopeOrigin:
			recs = origRecs
		default:
			recs = outerRecs
		}
		if len(recs) > 0 {
			scopedItem := library.ItemMetadata{NotePages: recs, Media: cached.Media}
			pages := buildDouyinNoteRenderPages(nil, &scopedItem)
			for i := range pages {
				if isWeiboGIFURL(pages[i].ImageRel) {
					pages[i].IsGIF = true
				}
				if !offline && i < len(items) {
					it := items[i]
					if pages[i].ImageURL == "" {
						pages[i].ImageURL = firstNonEmptyStrUI(it.ImageURL, it.PublicPreviewURL)
						pages[i].FallbackImageURLs = weiboMediaFallbackURLs(it, pages[i].ImageURL)
					}
					if pages[i].Kind == "live_photo" && pages[i].MotionURL == "" {
						pages[i].MotionURL = it.MotionURL
					}
					if pages[i].Kind == "video" && pages[i].VideoURL == "" {
						pages[i].VideoURL = it.MotionURL
					}
					if it.Kind == "gif" || isWeiboGIFURL(it.ImageURL) {
						pages[i].IsGIF = true
					}
				}
			}
			if !offline && len(items) > len(pages) {
				pages = append(pages, weiboMediaItemsToRenderPages(items[len(pages):], false)...)
			}
			return pages
		}
	}

	if cached != nil && len(cached.NotePages) == 0 && len(cached.Media) > 0 {
		var outerMedia, origMedia, nestedMedia []library.MediaFile
		hasTagged := false
		for _, m := range cached.Media {
			if m.Role == "image" && (m.FromOrigin || m.FromNestedOrigin) {
				hasTagged = true
				break
			}
		}
		var allImgs []library.MediaFile
		for _, m := range cached.Media {
			if m.Role == "image" {
				allImgs = append(allImgs, m)
			}
		}
		if hasTagged {
			for _, m := range allImgs {
				switch effectiveMediaScope(cached, m.FromOrigin, m.FromNestedOrigin) {
				case mediaScopeNestedOrigin:
					nestedMedia = append(nestedMedia, m)
				case mediaScopeOrigin:
					origMedia = append(origMedia, m)
				default:
					outerMedia = append(outerMedia, m)
				}
			}
		} else if !offline && scope != mediaScopeNestedOrigin && (fromOrigin || outerImageCount < len(allImgs)) {
			splitAt := min(max(0, outerImageCount), len(allImgs))
			outerMedia = allImgs[:splitAt]
			origMedia = allImgs[splitAt:]
		} else if offline && cached.Origin != nil && !cached.Origin.Unavailable && isGenericWeiboRetweetText(cached.Text) {
			origMedia = allImgs
		} else {
			outerMedia = allImgs
		}
		var chosen []library.MediaFile
		switch scope {
		case mediaScopeNestedOrigin:
			chosen = nestedMedia
		case mediaScopeOrigin:
			chosen = origMedia
		default:
			chosen = outerMedia
		}
		if len(chosen) > 0 {
			pages := buildDouyinNoteRenderPages(nil, &library.ItemMetadata{Media: chosen})
			for i := range pages {
				if pages[i].NoWatermarkRel == "" {
					pages[i].NoWatermarkRel = findCompanionNoWatermarkRel(cached, pages[i].ImageRel)
				}
				if isWeiboGIFURL(pages[i].ImageRel) {
					pages[i].IsGIF = true
				}
				if !offline && i < len(items) {
					it := items[i]
					if pages[i].ImageURL == "" {
						pages[i].ImageURL = firstNonEmptyStrUI(it.ImageURL, it.PublicPreviewURL)
						pages[i].FallbackImageURLs = weiboMediaFallbackURLs(it, pages[i].ImageURL)
					}
					if pages[i].Kind == "live_photo" && pages[i].MotionURL == "" {
						pages[i].MotionURL = it.MotionURL
					}
					if it.Kind == "gif" || isWeiboGIFURL(it.ImageURL) {
						pages[i].IsGIF = true
					}
				}
			}
			if !offline && len(items) > len(pages) {
				pages = append(pages, weiboMediaItemsToRenderPages(items[len(pages):], false)...)
			}
			return pages
		}
	}

	return weiboMediaItemsToRenderPages(items, offline)
}

func weiboCardKindLabel(card *service.WeiboRichCardDTO) string {
	return richCardKindLabelForSite("weibo", card)
}

func isWeiboUserProfileURLUI(rawURL string) bool {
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
	rawParts := strings.Split(u.Path, "/")
	parts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		if trimmed := strings.TrimSpace(seg); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	return len(parts) == 2 && (strings.EqualFold(parts[0], "u") || strings.EqualFold(parts[0], "n"))
}

func richCardURLHostUI(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	host := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(u.Hostname())), "www.")
	return host
}

func isRootCoverMediaRelPath(rel string) bool {
	rel = strings.TrimSpace(rel)
	return rel != "" && !strings.ContainsAny(rel, "/\\")
}

func itemHasMissingVideoEntry(missing []library.MissingRecord) bool {
	for _, m := range missing {
		if strings.EqualFold(strings.TrimSpace(m.Item), "video.mp4") {
			return true
		}
	}
	return false
}

func findWeiboLocalCardCover(item *library.ItemMetadata, fromOrigin bool) string {
	if item == nil || normalizeSiteIDUI(item.Site) != "weibo" {
		return ""
	}
	// Card-only Weibo posts save their card thumbnail as root-level cover.<ext>
	// (weibo_plan.go: len(plan.Pages)==0 && non-video). Never steal a video cover
	// or mixed NotePage images/NN.* thumbnail for an unrelated rich card.
	if item.DouyinVideo != nil || itemHasVideoRole(*item) || len(item.Parts) > 0 ||
		item.Live != nil || len(item.NotePages) > 0 || itemHasMissingVideoEntry(item.Missing) {
		return ""
	}
	if fromOrigin {
		if item.Origin == nil || item.Origin.Card == nil {
			return ""
		}
		for _, mf := range item.Media {
			if mf.Role == "cover" && mf.FromOrigin && isRootCoverMediaRelPath(mf.Path) {
				return mf.Path
			}
		}
		if item.Card == nil {
			for _, mf := range item.Media {
				if mf.Role == "cover" && isRootCoverMediaRelPath(mf.Path) {
					return mf.Path
				}
			}
		}
		return ""
	}
	if item.Card == nil {
		return ""
	}
	for _, mf := range item.Media {
		if mf.Role == "cover" && !mf.FromOrigin && isRootCoverMediaRelPath(mf.Path) {
			return mf.Path
		}
	}
	return ""
}

func richCardKindLabelForSite(siteID string, card *service.WeiboRichCardDTO) string {
	if card == nil {
		return ""
	}
	isWeibo := normalizeSiteIDUI(siteID) == "weibo"
	rawLabel := strings.TrimSpace(card.Label)
	if isWeibo && (rawLabel == "" || rawLabel == "网页链接") && isWeiboUserProfileURLUI(card.URL) {
		return "微博主页"
	}
	if rawLabel != "" {
		return rawLabel
	}
	switch strings.ToLower(strings.TrimSpace(card.Kind)) {
	case "article":
		if isWeibo {
			return "头条文章"
		}
		return "专栏"
	case "vote":
		return "投票"
	case "music":
		return "音乐"
	case "live":
		if isWeibo {
			return "微博直播"
		}
		return "直播"
	default:
		return "外链卡片"
	}
}

func richCardPlaceholderIconName(kind, label, rawURL string) string {
	if label == "微博主页" || isWeiboUserProfileURLUI(rawURL) {
		return "user"
	}
	switch kind {
	case "live":
		return "live"
	case "article":
		return "bookmark"
	default:
		if label == "影视词条" || label == "视频合集" {
			return "video"
		}
		return "link"
	}
}

func resolveRichCardDisplayTexts(siteID string, card *service.WeiboRichCardDTO) (label, primaryTitle, secondaryText string, showTopLabel bool) {
	label = richCardKindLabelForSite(siteID, card)
	kind := strings.ToLower(strings.TrimSpace(card.Kind))
	host := richCardURLHostUI(card.URL)

	primaryTitle = strings.TrimSpace(card.Title)
	subtitle := strings.TrimSpace(card.Desc)
	if primaryTitle == "" && subtitle != "" {
		// Promote legacy cached card descriptions (e.g. Weibo user profile cards
		// saved before content1->Title promotion) to primary bold title.
		primaryTitle = subtitle
		subtitle = ""
	}
	if primaryTitle == "" {
		primaryTitle = firstNonEmptyStrUI(host, label)
	}
	if subtitle == primaryTitle {
		subtitle = ""
	}

	if subtitle != "" {
		secondaryText = subtitle
		showTopLabel = kind != "" && kind != "webpage" && label != ""
		if !showTopLabel && (label == "超话/话题" || label == "地点" || label == "影视词条" || label == "视频合集") {
			showTopLabel = true
		}
	} else {
		secondaryText = label
		if host != "" && (label == "网页链接" || label == "外链卡片" || label == "") && !strings.EqualFold(primaryTitle, host) {
			if label != "" {
				secondaryText = label + " · " + host
			} else {
				secondaryText = host
			}
		}
		if secondaryText == primaryTitle {
			secondaryText = ""
		}
	}
	return label, primaryTitle, secondaryText, showTopLabel
}

func (a *App) renderWeiboRichCard(c *ui.Context, card *service.WeiboRichCardDTO, offline bool) {
	a.renderRichCardForSiteWithLocalCover(c, "weibo", card, offline, "", "")
}

func (a *App) renderWeiboRichCardWithLocalCover(c *ui.Context, card *service.WeiboRichCardDTO, offline bool, localItemKey, localRelCover string) {
	a.renderRichCardForSiteWithLocalCover(c, "weibo", card, offline, localItemKey, localRelCover)
}

func (a *App) renderRichCardForSite(c *ui.Context, siteID string, card *service.WeiboRichCardDTO, offline bool) {
	a.renderRichCardForSiteWithLocalCover(c, siteID, card, offline, "", "")
}

func (a *App) renderRichCardForSiteWithLocalCover(c *ui.Context, siteID string, card *service.WeiboRichCardDTO, offline bool, localItemKey, localRelCover string) {
	if card == nil {
		return
	}
	isWeibo := normalizeSiteIDUI(siteID) == "weibo"
	kind := strings.ToLower(strings.TrimSpace(card.Kind))
	label, primaryTitle, secondaryText, showTopLabel := resolveRichCardDisplayTexts(siteID, card)
	cardLabel := "微博卡片：" + kind
	openLabel := "微博卡片在浏览器中打开：" + kind
	if !isWeibo {
		cardLabel = "外部卡片：" + kind
		openLabel = "卡片在浏览器中打开：" + kind
	}

	var coverBmp *ui.Bitmap
	if strings.TrimSpace(localItemKey) != "" && strings.TrimSpace(localRelCover) != "" {
		coverBmp = a.lookupLocalBitmapEdge(localItemKey, localRelCover, gridThumbEdge)
	}
	if coverBmp == nil && !offline && strings.TrimSpace(card.CoverURL) != "" {
		coverBmp = a.lookupRemoteBitmap(card.CoverURL)
	}

	targetURL := strings.TrimSpace(card.URL)
	iconName := richCardPlaceholderIconName(kind, label, targetURL)
	renderCardRow := func(hovered bool) {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).ClipX().Children(func() {
			if coverBmp != nil {
				ui.Box(c).Size(56, 56).Radius(8).Clip().Shrink(0).Background(ColorBgMain).Children(func() {
					ui.Image(c, coverBmp).Size(56, 56).Fit(ui.Cover)
				})
			} else {
				ui.Box(c).
					Size(44, 44).
					Radius(8).
					Shrink(0).
					Background(ColorBgMain).
					Border(1, ColorBorder).
					AlignItems(ui.Center).
					Justify(ui.Center).
					Children(func() {
						DrawIcon(c, iconName, 18, ColorTextMuted, 1.75)
					})
			}
			ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
				if showTopLabel && label != "" {
					ui.Text(c, label).FontSize(11).FontWeight(600).TextColor(ColorTextMuted).SingleLine()
				}
				if primaryTitle != "" {
					ui.Text(c, primaryTitle).FontSize(14).LineHeight(LineHeightCompact).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
				}
				if secondaryText != "" {
					ui.Text(c, secondaryText).FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(2)
				}
			})
			if targetURL != "" {
				iconCol := ColorTextMuted
				if hovered {
					iconCol = ColorInfoBlue
				}
				ui.Box(c).Shrink(0).Padding(0, 2).Children(func() {
					DrawIcon(c, "external-link", 15, iconCol, 1.75)
				})
			}
		})
	}

	ui.Column(c).
		Label(cardLabel).
		FillWidth().
		Gap(6).
		ClipX().
		Children(func() {
			if targetURL != "" {
				tip := "在浏览器中打开"
				if host := richCardURLHostUI(targetURL); host != "" {
					tip = "在浏览器中打开 · " + host
				}
				btn := ui.ButtonBase(c).
					Label(openLabel).
					Tooltip(tip).
					FillWidth().
					Padding(8, 12).
					Radius(10).
					Background(ColorBgSecondary).
					Border(1, ColorBorder).
					ClipX()
				hovered := btn.Hovered()
				if hovered {
					btn.Background(ColorHover)
				}
				btn.Children(func() {
					renderCardRow(hovered)
				})
				if btn.Clicked() {
					a.openExternalURL(targetURL)
				}
			} else {
				ui.Box(c).
					FillWidth().
					Padding(8, 12).
					Radius(10).
					Background(ColorBgSecondary).
					Border(1, ColorBorder).
					ClipX().
					Children(func() {
						renderCardRow(false)
					})
			}
			if isWeibo && kind == "live" {
				ui.Box(c).Label("微博直播不支持提示").FillWidth().Padding(0, 4).Children(func() {
					ui.Text(c, "微博直播暂不支持录制，可以在浏览器中打开").
						FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(2)
				})
			}
		})
}

func weiboPostTypeLabel(p service.WeiboPostView) string {
	if p.IsFastRetweet {
		return "快转"
	}
	if p.IsRetweet || p.Retweeted != nil {
		return "转发微博"
	}
	if p.Video != nil {
		return "视频"
	}
	if len(p.Images) > 0 {
		return "图文"
	}
	return "微博"
}

func (a *App) weiboPostToPostCard(p service.WeiboPostView, fallbackUser *service.WeiboUserView) PostCardData {
	authorUID := strings.TrimSpace(p.Author.UID)
	authorName := strings.TrimSpace(p.Author.ScreenName)
	authorFace := strings.TrimSpace(p.Author.AvatarURL)
	var forUID, forName string
	if fallbackUser != nil {
		forUID = strings.TrimSpace(fallbackUser.UID)
		forName = strings.TrimSpace(fallbackUser.ScreenName)
		if authorUID == "" {
			authorUID = forUID
		}
		if authorName == "" {
			authorName = forName
		}
		if authorFace == "" {
			authorFace = strings.TrimSpace(fallbackUser.AvatarURL)
		}
	}

	itemKey := p.CacheKey
	if itemKey == "" && p.Mid != "" {
		itemKey = library.CanonicalItemKey("weibo", "dynamic", p.Mid)
	}
	dot := p.CacheState.Dot
	cached := dot == "green" || dot == "yellow"
	var cachedItem *library.ItemMetadata
	if p.CachedItem != nil {
		cachedItem = p.CachedItem
	}
	if itemKey != "" && a.backend != nil {
		if stMap := a.backend.States([]string{itemKey}); len(stMap) > 0 {
			if st, ok := stMap[itemKey]; ok && st.Dot != "" {
				dot = st.Dot
				cached = dot == "green" || dot == "yellow"
			}
		}
		if cachedItem == nil && cached {
			if it, ok, err := a.backend.GetLibraryItem(itemKey); err == nil && ok {
				cachedItem = &it
			}
		}
	}

	var notePages []douyinNoteRenderPage
	if len(p.Images) > 0 {
		notePages = weiboMediaToNotePagesScoped(p.Images, cachedItem, false, len(p.Images), false)
	}

	cachedAudioRel := ""
	if cachedItem != nil && cachedItem.Music != nil {
		cachedAudioRel = strings.TrimSpace(cachedItem.Music.File)
	}
	var videoCard *PostVideo
	var audioCard *PostAudio
	if p.Video != nil {
		if p.Video.AudioOnly {
			audioCard = &PostAudio{
				Key:         "wb-feed-audio:" + p.Mid,
				Title:       firstNonEmptyStrUI(p.Video.Title, "微博音频"),
				Author:      authorName,
				DurationSec: p.Video.DurationSec,
				ItemKey:     itemKey,
				LocalFile:   cachedAudioRel,
				OnlineURL:   p.Video.VideoURL,
			}
		} else {
			hasLocalVid, relCover, _, _ := cachedItemHasVideoForScope(cachedItem, false, p.Retweeted != nil && p.Retweeted.Video != nil)
			videoCard = &PostVideo{
				BVID:       firstNonEmptyStrUI(p.Video.ObjectID, p.Mid),
				Title:      firstNonEmptyStrUI(p.Video.Title, "微博视频"),
				CoverURL:   firstNonEmptyStrUI(p.Video.CoverURL, p.Video.PublicCoverURL),
				RelCover:   relCover,
				Duration:   FormatDuration(p.Video.DurationSec),
				ItemKey:    itemKey,
				Cached:     cached && hasLocalVid,
				Status:     dot,
				QualityTag: formatWeiboVideoSpec(p.Video),
			}
		}
	}

	var origin *PostCardData
	originUnavailable := ""
	if p.Retweeted != nil {
		rt := p.Retweeted
		if rt.Unavailable {
			originUnavailable = firstNonEmptyStrUI(rt.UnavailableReason, "原微博已删除或不可查看")
		} else {
			var origNotePages []douyinNoteRenderPage
			if len(rt.Images) > 0 {
				origNotePages = weiboMediaToNotePagesScoped(rt.Images, cachedItem, true, len(p.Images), false)
			}
			var origVideo *PostVideo
			var origAudio *PostAudio
			if rt.Video != nil {
				if rt.Video.AudioOnly {
					origLocalAudio := ""
					if audioCard == nil {
						origLocalAudio = cachedAudioRel
					}
					origAudio = &PostAudio{
						Key:         "wb-orig-audio:" + firstNonEmptyStrUI(rt.Mid, p.Mid),
						Title:       firstNonEmptyStrUI(rt.Video.Title, "微博音频"),
						Author:      firstNonEmptyStrUI(rt.Author.ScreenName, "原博主"),
						DurationSec: rt.Video.DurationSec,
						ItemKey:     itemKey,
						LocalFile:   origLocalAudio,
						OnlineURL:   rt.Video.VideoURL,
					}
				} else {
					hasOrigVid, origRelCover, _, _ := cachedItemHasVideoForScope(cachedItem, true, p.Video != nil)
					origVideo = &PostVideo{
						BVID:       firstNonEmptyStrUI(rt.Video.ObjectID, rt.Mid, p.Mid),
						Title:      firstNonEmptyStrUI(rt.Video.Title, "微博视频"),
						CoverURL:   firstNonEmptyStrUI(rt.Video.CoverURL, rt.Video.PublicCoverURL),
						RelCover:   origRelCover,
						Duration:   FormatDuration(rt.Video.DurationSec),
						ItemKey:    itemKey,
						Cached:     cached && hasOrigVid,
						Status:     dot,
						QualityTag: formatWeiboVideoSpec(rt.Video),
					}
				}
			}
			origin = &PostCardData{
				ItemKey:             itemKey,
				Site:                "weibo",
				AuthorUID:           rt.Author.UID,
				AuthorName:          firstNonEmptyStrUI(rt.Author.ScreenName, "原博主"),
				AuthorFace:          rt.Author.AvatarURL,
				PubTs:               rt.CreatedAt,
				TypeLabel:           weiboPostTypeLabel(*rt),
				Text:                firstNonEmptyStrUI(rt.Text, rt.TextRaw),
				Links:               weiboPostLinksUI(rt, cachedItem, true),
				NotePages:           origNotePages,
				Video:               origVideo,
				Audio:               origAudio,
				WeiboCard:           rt.Card,
				WeiboCardLocalCover: findWeiboLocalCardCover(cachedItem, true),
				WeiboMid:            rt.Mid,
				URL:                 rt.CanonicalURL,
				Incomplete:          p.OriginIncomplete,
			}
		}
	}

	postCopy := p
	coverPreview := ""
	if p.Video != nil {
		coverPreview = firstNonEmptyStrUI(p.Video.CoverURL, p.Video.PublicCoverURL)
	} else if len(p.Images) > 0 {
		coverPreview = firstNonEmptyStrUI(p.Images[0].ImageURL, p.Images[0].PublicPreviewURL)
	} else if p.Retweeted != nil && !p.Retweeted.Unavailable {
		if p.Retweeted.Video != nil {
			coverPreview = firstNonEmptyStrUI(p.Retweeted.Video.CoverURL, p.Retweeted.Video.PublicCoverURL)
		} else if len(p.Retweeted.Images) > 0 {
			coverPreview = firstNonEmptyStrUI(p.Retweeted.Images[0].ImageURL, p.Retweeted.Images[0].PublicPreviewURL)
		}
	}
	text := firstNonEmptyStrUI(p.Text, p.TextRaw)
	cacheVia := weiboCacheViaForContext(&postCopy, forUID, forName)

	return PostCardData{
		Key:                 "wb:" + p.Mid,
		ItemKey:             itemKey,
		Site:                "weibo",
		Kind:                "dynamic",
		RawID:               p.Mid,
		AuthorUID:           authorUID,
		AuthorName:          authorName,
		AuthorFace:          authorFace,
		PubTs:               p.CreatedAt,
		TypeLabel:           weiboPostTypeLabel(p),
		Text:                text,
		Links:               weiboPostLinksUI(&p, cachedItem, false),
		URL:                 p.CanonicalURL,
		Pinned:              p.IsTop,
		VisibleLabel:        p.VisibleLabel,
		Cached:              cached,
		DotStatus:           dot,
		DotLabel:            "已缓存：" + p.Mid,
		NotePages:           notePages,
		Video:               videoCard,
		Audio:               audioCard,
		WeiboCard:           p.Card,
		WeiboCardLocalCover: findWeiboLocalCardCover(cachedItem, false),
		WeiboMid:            p.Mid,
		WeiboCacheVia:       cacheVia,
		Origin:              origin,
		OriginUnavailable:   originUnavailable,
		LibItem:             cachedItem,
		OpenBtnLabel:        "打开微博：" + p.Mid,
		CacheBtnLabel:       "缓存微博：" + p.Mid,
		OnOpenPost: func() {
			if forUID != "" {
				a.openWeiboPostForPreview(postCopy.Mid, clampRunes(text, 40), authorName, authorUID, coverPreview, postCopy.CanonicalURL, forUID, forName)
			} else {
				a.OpenWeiboPost(postCopy.Mid, clampRunes(text, 40), authorName, authorUID, coverPreview, postCopy.CanonicalURL)
			}
		},
	}
}

// renderWeiboPostRoute draws /weibo/post/:mid, standalone /weibo/video, or
// offline /library/item for cached Weibo items (FR-WB-003).
func (a *App) renderWeiboPostRoute(c *ui.Context, viewportHeight float32) {
	if a.Opening != nil {
		a.renderOpening(c)
		return
	}
	offline := a.CurrentRoute == RouteLibraryItem && a.CurrentLibraryDetail != nil
	if offline {
		a.renderWeiboOfflineDetail(c, *a.CurrentLibraryDetail)
		return
	}
	if a.CurrentWeiboPost == nil && a.CurrentWeiboVideo != nil {
		a.renderWeiboStandaloneVideo(c, a.CurrentWeiboVideo)
		return
	}
	if a.CurrentWeiboPost == nil {
		ui.Column(c).Grow(1).FillWidth().Padding(32, 16).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "未加载微博内容").FontSize(15).FontWeight(600).TextColor(ColorTextMain)
			ui.Text(c, "可在解析页粘贴微博链接或分享文本打开。").FontSize(13).TextColor(ColorTextMuted)
		})
		return
	}
	a.renderWeiboOnlinePostDetail(c, a.CurrentWeiboPost)
}

func (a *App) renderWeiboOnlinePostDetail(c *ui.Context, post *service.WeiboPostView) {
	itemKey := post.CacheKey
	if itemKey == "" && post.Mid != "" {
		itemKey = library.CanonicalItemKey("weibo", "dynamic", post.Mid)
	}
	var cachedItem *library.ItemMetadata
	if post.CachedItem != nil {
		cachedItem = post.CachedItem
	}
	dot := post.CacheState.Dot
	if itemKey != "" && a.backend != nil {
		if stMap := a.backend.States([]string{itemKey}); len(stMap) > 0 {
			if st, ok := stMap[itemKey]; ok && st.Dot != "" {
				dot = st.Dot
			}
		}
		if it, ok, err := a.backend.GetLibraryItem(itemKey); err == nil && ok {
			cachedItem = &it
			if dot == "" {
				dot = library.ComputeDotState(it).Dot
			}
		}
	}

	authorUID := strings.TrimSpace(post.Author.UID)
	authorName := firstNonEmptyStrUI(post.Author.ScreenName, "未知博主")
	openAuthor := func() {
		if authorUID != "" {
			a.OpenWeiboUser(authorUID, authorName)
		}
	}

	// Article / vote / live degraded cards MUST NOT show a video cache button
	// unless the retweeted origin carries cacheable images or video.
	hasRetweetMedia := post.Retweeted != nil && !post.Retweeted.Unavailable &&
		(len(post.Retweeted.Images) > 0 || post.Retweeted.Video != nil)
	hasDegradedNoVideoCard := post.Card != nil && post.Video == nil && len(post.Images) == 0 && !hasRetweetMedia &&
		(post.Card.Kind == "article" || post.Card.Kind == "vote" || post.Card.Kind == "live")

	ui.Scroll(c).Grow(1).FillWidth().ClipX().Children(func() {
		ui.Column(c).FillWidth().Padding(16).Gap(14).ClipX().Children(func() {
			// 1. Author & Primary Action Header
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).ClipX().Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(10).Grow(1).ClipX().Children(func() {
					a.renderAccountAvatar(c, "weibo", authorName, authorUID, 0, 44, false, "打开微博博主："+authorUID, openAuthor, post.Author.AvatarURL)
					ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
							btn := ui.ButtonBase(c).Label("微博详情作者：" + authorUID).Padding(0).Children(func() {
								ui.Text(c, authorName).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
							})
							if btn.Clicked() {
								openAuthor()
							}
							renderSiteSmallBadgeWithDot(c, "weibo", "微博详情站点标记")
							if post.IsTop {
								ui.Box(c).Padding(1, 6).Radius(4).Background(ColorAccentBg).Children(func() {
									ui.Text(c, "置顶").FontSize(11).FontWeight(600).TextColor(ColorAccent).SingleLine()
								})
							}
						})
						var metaParts []string
						if post.CreatedAt > 0 {
							metaParts = append(metaParts, FormatTimestamp(post.CreatedAt))
						}
						if post.EditCount > 0 {
							metaParts = append(metaParts, fmt.Sprintf("已编辑 %d 次", post.EditCount))
						}
						if s := strings.TrimSpace(post.RegionName); s != "" {
							metaParts = append(metaParts, s)
						}
						if s := strings.TrimSpace(post.Source); s != "" {
							metaParts = append(metaParts, "来自 "+s)
						}
						if len(metaParts) > 0 {
							ui.Text(c, strings.Join(metaParts, " · ")).FontSize(12).TextColor(ColorTextMuted).SingleLine()
						}
						if vr := strings.TrimSpace(post.Author.VerifiedReason); vr != "" {
							ui.Text(c, vr).FontSize(12).TextColor(ColorTextMuted).SingleLine()
						}
					})
				})

				ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(8).Children(func() {
					if dot != "" && dot != "none" {
						DrawStatusDot(c, dot, "微博缓存状态："+post.Mid)
					}
					if !hasDegradedNoVideoCard && post.Mid != "" {
						cacheLabel := "缓存微博"
						if (post.Video != nil && post.Video.AudioOnly && len(post.Images) == 0) ||
							(post.Retweeted != nil && !post.Retweeted.Unavailable && post.Retweeted.Video != nil && post.Retweeted.Video.AudioOnly && len(post.Images) == 0 && len(post.Retweeted.Images) == 0) {
							cacheLabel = "缓存音频"
						} else if (post.Video != nil && len(post.Images) == 0) ||
							(post.Retweeted != nil && !post.Retweeted.Unavailable && post.Retweeted.Video != nil && len(post.Images) == 0 && len(post.Retweeted.Images) == 0) {
							cacheLabel = "缓存视频"
						} else if len(post.Images) > 0 || (post.Retweeted != nil && !post.Retweeted.Unavailable && len(post.Retweeted.Images) > 0) {
							cacheLabel = "缓存图文"
						}
						if dot == "green" {
							cacheLabel = "重新缓存"
						}
						busy := a.isPending("cache-weibo-post:" + post.Mid)
						if AccentPillButton(c, cacheLabel, "缓存当前微博").Disabled(busy).Clicked() && !busy {
							a.cacheWeiboPostNow(post.Mid, a.weiboCacheViaFor(post))
						}
					}

					menuKey := "wb-detail:" + post.Mid
					open := a.PostMenuKey == menuKey
					MoreMenuButton(c, "微博详情更多", 32, &open, func(m *ui.Menu) {
						if !hasDegradedNoVideoCard && post.Mid != "" && dot != "green" {
							if m.Item("缓存").Chosen() {
								a.cacheWeiboPostNow(post.Mid, a.weiboCacheViaFor(post))
							}
						}
						targetURL := firstNonEmptyStrUI(post.CanonicalURL, "https://weibo.com/detail/"+post.Mid)
						if targetURL != "" {
							if m.Item("复制链接").Chosen() {
								c.WriteClipboard(targetURL)
								a.notifyInfo("已复制链接")
							}
							if m.Item("在浏览器中打开").Chosen() {
								a.openExternalURL(targetURL)
							}
						}
						if cachedItem != nil && itemKey != "" {
							if !cachedItem.IsArchivedSnapshot() {
								if m.Item("强制重新下载").Chosen() {
									a.openForceRecacheConfirm(itemKey, firstNonEmptyStrUI(cachedItem.Title, post.Text, post.Mid))
								}
							}
							if m.Item("打开文件夹").Chosen() {
								a.showError(a.backend.OpenItemFolder(itemKey))
							}
						}
					})
					keyedMenuOpen(&a.PostMenuKey, menuKey, open)
				})
			})

			// 2. Visible-Range Hint
			if strings.TrimSpace(post.VisibleLabel) != "" {
				ui.Row(c).
					Label("微博可见范围标记").
					FillWidth().
					Padding(8, 12).
					Radius(8).
					Background(ColorBgSecondary).
					AlignItems(ui.Center).
					Gap(6).
					Children(func() {
						DrawIcon(c, "eye", 15, ColorTextMuted, 1.7)
						ui.Text(c, post.VisibleLabel).FontSize(12).TextColor(ColorTextMuted).SingleLine()
					})
			}

			// 3. Full Body Text (Longtext rendered completely)
			body := firstNonEmptyStrUI(post.Text, post.TextRaw)
			if strings.TrimSpace(body) != "" {
				a.renderRichText(c, body, weiboPostLinksUI(post, cachedItem, false), richTextOptions{
					Label:      "微博正文",
					FontSize:   15,
					LineHeight: LineHeightBody,
					TextColor:  ColorTextMain,
					Site:       "weibo",
				})
			}

			// 4. Multi-image (>9 images shown in full) / GIF / LivePhoto / Mixed media in original order
			if len(post.Images) > 0 {
				pages := weiboMediaToNotePagesScoped(post.Images, cachedItem, false, len(post.Images), false)
				a.renderNotePagesGrid(c, itemKey, "weibo", pages, true)
			}

			var weiboCache previewCacheAction
			if !hasDegradedNoVideoCard && post.Mid != "" {
				midCopy := post.Mid
				var viaCopy *library.ItemVia
				if v := a.weiboCacheViaFor(post); v != nil {
					cp := *v
					viaCopy = &cp
				}
				backend := a.backend
				weiboCache = previewCacheAction{
					ItemKey:    itemKey,
					PendingKey: "cache-weibo-post:" + midCopy,
					Enqueue: func(ctx context.Context) error {
						if backend == nil {
							return fmt.Errorf("后端服务未初始化")
						}
						_, err := backend.CacheWeiboPost(ctx, midCopy, viaCopy)
						return err
					},
				}
			}

			// 5. Single Video Card or Audio-Only Bar (cover, duration, resolution/codec)
			if post.Video != nil {
				if post.Video.AudioOnly {
					localAudioRel := ""
					if cachedItem != nil && cachedItem.Music != nil {
						localAudioRel = cachedItem.Music.File
					}
					a.renderBGMBarForSite(c, "weibo", "wb-audio:"+post.Mid, "", firstNonEmptyStrUI(post.Video.Title, "微博音频"), authorName, false, post.Video.DurationSec, itemKey, localAudioRel, post.Video.VideoURL, "")
				} else {
					a.renderWeiboDetailVideoCard(c, post.Video, itemKey, cachedItem, false, post.Retweeted != nil && post.Retweeted.Video != nil, false, weiboCache)
				}
			}

			// 6. Degraded Rich Card (article, vote, music, webpage, live)
			if post.Card != nil {
				a.renderWeiboRichCardWithLocalCover(c, post.Card, false, itemKey, findWeiboLocalCardCover(cachedItem, false))
			}

			// 7. Retweet Origin Card (or degraded prompt when deleted/unavailable)
			if post.Retweeted != nil {
				a.renderWeiboRetweetCard(c, post.Retweeted, itemKey, cachedItem, len(post.Images), post.Video != nil, false, weiboCache)
			}

			// 7b. Collapsible Edit History Section (DEC-094, on-demand load when EditCount > 0)
			if post.EditCount > 0 || (cachedItem != nil && len(cachedItem.EditHistory) > 0) {
				a.renderWeiboOnlineEditHistory(c, post, itemKey, cachedItem)
			}

			// 8. Online-Only Stats Row (never shown in offline /library/item mode)
			ui.Row(c).
				Label("微博在线统计").
				FillWidth().
				Padding(10, 0, 0, 0).
				BorderWidth(1, 0, 0, 0).
				BorderColor(ColorBorder).
				Gap(18).
				AlignItems(ui.Center).
				Children(func() {
					ui.Text(c, "转发 "+FormatCount(int64(post.Stats.RepostsCount))).FontSize(13).TextColor(ColorTextMuted).SingleLine()
					ui.Text(c, "评论 "+FormatCount(int64(post.Stats.CommentsCount))).FontSize(13).TextColor(ColorTextMuted).SingleLine()
					ui.Text(c, "赞 "+FormatCount(int64(post.Stats.AttitudesCount))).FontSize(13).TextColor(ColorTextMuted).SingleLine()
				})
		})
	})
}

func (a *App) renderWeiboDetailVideoCard(c *ui.Context, v *service.WeiboVideoDTO, itemKey string, cachedItem *library.ItemMetadata, fromOrigin bool, hasOtherSideVideo bool, offline bool, cacheAct previewCacheAction) {
	if v == nil {
		return
	}
	hasLocalVideo, relCover, _, videoRel := cachedItemHasVideoForScope(cachedItem, fromOrigin, hasOtherSideVideo)
	coverURL := ""
	if !offline {
		coverURL = firstNonEmptyStrUI(v.CoverURL, v.PublicCoverURL)
	}
	dur := FormatDuration(v.DurationSec)
	spec := formatWeiboVideoSpec(v)
	hasPreviewURL := !offline && strings.TrimSpace(v.VideoURL) != ""

	card := ui.ButtonBase(c).
		Label("微博视频卡片").
		FillWidth().
		Radius(12).
		Border(1, ColorBorder).
		Background(ColorBgMain).
		Clip()
	if card.Hovered() {
		card.Background(ColorHover)
	}
	card.Children(func() {
		ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Start).ClipX().Children(func() {
			a.renderMediaThumb(c, itemKey, relCover, "", dur, "", hasLocalVideo || hasPreviewURL, 200, 112, coverURL)
			ui.Column(c).Grow(1).Basis(0).Padding(10, 12, 10, 0).Gap(4).ClipX().Children(func() {
				ui.Text(c, firstNonEmptyStrUI(v.Title, "微博视频")).FontSize(14).LineHeight(LineHeightCompact).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
				if spec != "" {
					ui.Text(c, spec).Label("微博视频规格").FontSize(12).TextColor(ColorTextMuted).SingleLine()
				}
				if hasLocalVideo {
					ui.Text(c, "已缓存到本地，点击播放").FontSize(12).TextColor(ColorDotGreen).SingleLine()
				} else if hasPreviewURL {
					ui.Text(c, "点击预览播放，或点上方「缓存」保存到本机").FontSize(12).TextColor(ColorInfoBlue).SingleLine()
				} else if !offline {
					ui.Box(c).Label("微博视频缓存提示").FillWidth().Children(func() {
						ui.Text(c, "点击上方「缓存」后可本机播放").FontSize(12).TextColor(ColorTextMuted).SingleLine()
					})
				}
			})
		})
	})
	if card.Clicked() {
		if hasLocalVideo && cachedItem != nil {
			a.openPlayerFile(*cachedItem, videoRel)
		} else if hasPreviewURL {
			a.openRemoteVideoPreviewWithCache("weibo", firstNonEmptyStrUI(v.Title, "微博视频"), v.VideoURL, false, cacheAct)
		} else if !offline {
			a.notifyInfo("点击上方「缓存」后可本机播放")
		}
	}
}

func (a *App) renderWeiboRetweetCard(c *ui.Context, rt *service.WeiboPostView, outerItemKey string, outerCachedItem *library.ItemMetadata, outerImageCount int, hasOuterVideo bool, offline bool, cacheAct previewCacheAction) {
	if rt == nil {
		return
	}
	if rt.Unavailable {
		ui.Row(c).
			Label("转发原微博不可用提示").
			FillWidth().
			Padding(12, 14).
			Radius(12).
			Background(ColorBgSecondary).
			Border(1, ColorBorder).
			AlignItems(ui.Center).
			Gap(8).
			ClipX().
			Children(func() {
				DrawIcon(c, "alert-circle", 16, ColorTextMuted, 1.75)
				ui.Text(c, firstNonEmptyStrUI(rt.UnavailableReason, "原微博已删除或不可查看")).
					FontSize(13).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(2)
			})
		return
	}
	rtAuthorUID := strings.TrimSpace(rt.Author.UID)
	rtAuthorName := firstNonEmptyStrUI(rt.Author.ScreenName, "原博主")
	bindKey := firstNonEmptyStrUI(outerItemKey, rt.CacheKey)
	bindCached := outerCachedItem
	if bindCached == nil {
		bindCached = rt.CachedItem
	}
	ui.Column(c).
		Label("转发原微博卡片").
		FillWidth().
		Padding(12, 14).
		Radius(12).
		Background(ColorBgSecondary).
		Border(1, ColorBorder).
		Gap(8).
		ClipX().
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(6).Grow(1).Basis(0).ClipX().Children(func() {
					var openOrig func()
					origAuthorLabel := ""
					origAuthorTip := ""
					if !offline && rtAuthorUID != "" {
						origAuthorLabel = "打开原微博博主"
						openOrig = func() { a.OpenWeiboUser(rtAuthorUID, rtAuthorName) }
					} else if offline {
						if u, ok := weiboUserURL(rtAuthorUID); ok {
							origAuthorLabel = "在浏览器打开原微博博主"
							origAuthorTip = u
							openOrig = func() { a.openExternalURL(u) }
						}
					}
					face := rt.Author.AvatarURL
					if offline {
						face = ""
					}
					a.renderAccountAvatar(c, "weibo", rtAuthorName, rtAuthorUID, 0, 24, false, "", openOrig, face)
					if openOrig != nil {
						btn := ui.ButtonBase(c).Padding(0).Shrink(1).ClipX()
						if origAuthorLabel != "" {
							btn.Label(origAuthorLabel)
						}
						if origAuthorTip != "" {
							btn.Tooltip(origAuthorTip)
						}
						col := ColorTextMain
						if btn.Hovered() {
							col = ColorAccent
						}
						btn.Children(func() {
							ui.Text(c, "@"+rtAuthorName).FontSize(13).FontWeight(600).TextColor(col).SingleLine()
						})
						if btn.Clicked() {
							openOrig()
						}
					} else {
						ui.Text(c, "@"+rtAuthorName).FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					}
					if rt.CreatedAt > 0 {
						ui.Text(c, "· "+FormatRelativeTime(rt.CreatedAt)).
							FontSize(12).
							TextColor(ColorTextMuted).
							Tooltip(FormatTimestamp(rt.CreatedAt)).
							SingleLine().
							Shrink(0)
					}
				})
				if !offline && strings.TrimSpace(rt.Mid) != "" {
					openOrigBtn := ui.ButtonBase(c).
						Label("打开原微博").
						Shrink(0).
						Padding(3, 10).
						Radius(999).
						Background(ColorBgMain).
						Border(1, ColorBorder)
					if openOrigBtn.Hovered() {
						openOrigBtn.Background(ColorHover)
					}
					openOrigBtn.Children(func() {
						ui.Text(c, "打开原微博").FontSize(12).FontWeight(600).TextColor(ColorInfoBlue).SingleLine()
					})
					if openOrigBtn.Clicked() {
						origText := firstNonEmptyStrUI(rt.Text, rt.TextRaw)
						a.OpenWeiboPost(rt.Mid, clampRunes(origText, 40), rtAuthorName, rtAuthorUID, "", rt.CanonicalURL)
					}
				} else if offline {
					if origURL, ok := weiboPostURL(rt.CanonicalURL, rt.Mid); ok {
						openOrigBtn := ui.ButtonBase(c).
							Label("在浏览器打开原微博："+firstNonEmptyStrUI(strings.TrimSpace(rt.Mid), "origin")).
							Tooltip(origURL).
							Shrink(0).
							Padding(3, 10).
							Radius(999).
							Background(ColorBgMain).
							Border(1, ColorBorder)
						if openOrigBtn.Hovered() {
							openOrigBtn.Background(ColorHover)
						}
						openOrigBtn.Children(func() {
							ui.Text(c, "原内容").FontSize(12).FontWeight(600).TextColor(ColorInfoBlue).SingleLine()
						})
						if openOrigBtn.Clicked() {
							a.openExternalURL(origURL)
						}
					}
				}
			})
			if txt := firstNonEmptyStrUI(rt.Text, rt.TextRaw); strings.TrimSpace(txt) != "" {
				a.renderRichText(c, txt, weiboPostLinksUI(rt, bindCached, true), richTextOptions{
					Label:      "转发原微博正文",
					FontSize:   14,
					LineHeight: LineHeightBody,
					TextColor:  ColorTextMain,
					Site:       "weibo",
				})
			}
			if len(rt.Images) > 0 || (offline && bindCached != nil) {
				pages := weiboMediaToNotePagesScoped(rt.Images, bindCached, true, outerImageCount, offline)
				if len(pages) > 0 {
					a.renderNotePagesGrid(c, bindKey, "weibo", pages, true)
				}
			}
			if rt.Video != nil {
				if rt.Video.AudioOnly {
					localAudioRel := ""
					if bindCached != nil && bindCached.Music != nil {
						localAudioRel = strings.TrimSpace(bindCached.Music.File)
					}
					onlineAudioURL := rt.Video.VideoURL
					if offline {
						onlineAudioURL = ""
					}
					a.renderBGMBarForSite(c, "weibo", "wb-rt-audio:"+firstNonEmptyStrUI(rt.Mid, bindKey), "", firstNonEmptyStrUI(rt.Video.Title, "微博音频"), rtAuthorName, false, rt.Video.DurationSec, bindKey, localAudioRel, onlineAudioURL, "")
				} else {
					a.renderWeiboDetailVideoCard(c, rt.Video, bindKey, bindCached, true, hasOuterVideo, offline, cacheAct)
				}
			}
			if rt.Card != nil {
				a.renderWeiboRichCardWithLocalCover(c, rt.Card, offline, bindKey, findWeiboLocalCardCover(bindCached, true))
			}
		})
}

func (a *App) renderWeiboStandaloneVideo(c *ui.Context, vv *service.WeiboVideoView) {
	itemKey := vv.CacheKey
	if itemKey == "" && vv.ObjectID != "" {
		itemKey = library.CanonicalItemKey("weibo", "video", vv.ObjectID)
	}
	var cachedItem *library.ItemMetadata
	if vv.CachedItem != nil {
		cachedItem = vv.CachedItem
	}
	dot := vv.CacheState.Dot
	if itemKey != "" && a.backend != nil {
		if stMap := a.backend.States([]string{itemKey}); len(stMap) > 0 {
			if st, ok := stMap[itemKey]; ok && st.Dot != "" {
				dot = st.Dot
			}
		}
		if it, ok, err := a.backend.GetLibraryItem(itemKey); err == nil && ok {
			cachedItem = &it
			if dot == "" {
				dot = library.ComputeDotState(it).Dot
			}
		}
	}

	authorUID := strings.TrimSpace(vv.AuthorUID)
	authorName := firstNonEmptyStrUI(vv.AuthorName, "微博作者")
	var openAuthor func()
	if authorUID != "" {
		openAuthor = func() {
			a.OpenWeiboUser(authorUID, authorName)
		}
	}

	ui.Scroll(c).Grow(1).FillWidth().ClipX().Children(func() {
		ui.Column(c).FillWidth().Padding(16).Gap(14).ClipX().Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).ClipX().Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(10).Grow(1).ClipX().Children(func() {
					a.renderAccountAvatar(c, "weibo", authorName, authorUID, 0, 44, false, "", openAuthor)
					ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
							if openAuthor != nil {
								nameBtn := ui.ButtonBase(c).Label("打开微博视频作者").Padding(0).Shrink(1).ClipX()
								col := ColorTextMain
								if nameBtn.Hovered() {
									col = ColorAccent
								}
								nameBtn.Children(func() {
									ui.Text(c, authorName).FontSize(15).FontWeight(600).TextColor(col).SingleLine()
								})
								if nameBtn.Clicked() {
									openAuthor()
								}
							} else {
								ui.Text(c, authorName).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
							}
							renderSiteSmallBadgeWithDot(c, "weibo", "微博视频详情站点标记")
						})
					})
				})
				ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(8).Children(func() {
					if dot != "" && dot != "none" {
						DrawStatusDot(c, dot, "微博视频缓存状态："+vv.ObjectID)
					}
					if vv.ObjectID != "" {
						isAudioOnly := vv.Video != nil && vv.Video.AudioOnly
						label := "缓存视频"
						a11yLabel := "缓存当前微博视频"
						if isAudioOnly {
							label = "缓存音频"
							a11yLabel = "缓存当前微博音频"
						}
						if dot == "green" {
							label = "重新缓存"
						}
						busy := a.isPending("cache-weibo-video:" + vv.ObjectID)
						if AccentPillButton(c, label, a11yLabel).Disabled(busy).Clicked() && !busy {
							a.cacheWeiboVideoNow(vv.ObjectID)
						}
					}
					menuKey := "wb-video:" + vv.ObjectID
					open := a.PostMenuKey == menuKey
					MoreMenuButton(c, "微博视频详情更多", 32, &open, func(m *ui.Menu) {
						targetURL := firstNonEmptyStrUI(vv.CanonicalURL, "https://weibo.com/tv/show/"+vv.ObjectID)
						if targetURL != "" {
							if m.Item("复制链接").Chosen() {
								c.WriteClipboard(targetURL)
								a.notifyInfo("已复制链接")
							}
							if m.Item("在浏览器中打开").Chosen() {
								a.openExternalURL(targetURL)
							}
						}
						if cachedItem != nil && itemKey != "" {
							if !cachedItem.IsArchivedSnapshot() {
								if m.Item("强制重新下载").Chosen() {
									a.openForceRecacheConfirm(itemKey, firstNonEmptyStrUI(cachedItem.Title, vv.Title, vv.ObjectID))
								}
							}
							if m.Item("打开文件夹").Chosen() {
								a.showError(a.backend.OpenItemFolder(itemKey))
							}
						}
					})
					keyedMenuOpen(&a.PostMenuKey, menuKey, open)
				})
			})

			if strings.TrimSpace(vv.Title) != "" {
				ui.Text(c, vv.Title).FontSize(16).LineHeight(LineHeightCompact).FontWeight(600).TextColor(ColorTextMain)
			}
			if vv.Video != nil {
				if vv.Video.AudioOnly {
					localAudioRel := ""
					if cachedItem != nil && cachedItem.Music != nil {
						localAudioRel = cachedItem.Music.File
					}
					a.renderBGMBarForSite(c, "weibo", "wb-video-audio:"+vv.ObjectID, "", firstNonEmptyStrUI(vv.Video.Title, vv.Title, "微博音频"), authorName, false, vv.Video.DurationSec, itemKey, localAudioRel, vv.Video.VideoURL, "")
				} else {
					var videoCache previewCacheAction
					if vv.ObjectID != "" {
						oidCopy := vv.ObjectID
						backend := a.backend
						videoCache = previewCacheAction{
							ItemKey:    itemKey,
							PendingKey: "cache-weibo-video:" + oidCopy,
							Enqueue: func(ctx context.Context) error {
								if backend == nil {
									return fmt.Errorf("后端服务未初始化")
								}
								_, err := backend.CacheWeiboVideo(ctx, oidCopy)
								return err
							},
						}
					}
					a.renderWeiboDetailVideoCard(c, vv.Video, itemKey, cachedItem, false, false, false, videoCache)
				}
			}
		})
	})
}

func (a *App) renderWeiboOfflineDetail(c *ui.Context, item library.ItemMetadata) {
	outerPages := weiboMediaToNotePagesScoped(nil, &item, false, 0, true)
	originPages := weiboMediaToNotePagesScoped(nil, &item, true, 0, true)
	hasVideo := itemHasVideoRole(item)
	videoFromOrigin := itemVideoBelongsToOrigin(&item)
	dur := item.Duration
	for _, m := range item.Media {
		if m.Role == "video" && dur == 0 && m.Duration > 0 {
			dur = m.Duration
		}
	}
	isForward := item.IsForwardContent() || item.Origin != nil
	crossAccountForward := item.Via != nil && item.Via.Reason == library.ViaForward &&
		strings.TrimSpace(item.Via.UID) != "" &&
		strings.TrimSpace(item.Via.UID) != strings.TrimSpace(item.Author.UID)

	ui.Scroll(c).Grow(1).FillWidth().ClipX().Children(func() {
		ui.Column(c).FillWidth().Padding(16).Gap(14).ClipX().Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).ClipX().Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(10).Grow(1).ClipX().Children(func() {
					authorDisplay := firstNonEmptyStrUI(item.Author.Name, "微博博主")
					var openAuthor func()
					authorTip := ""
					if u, ok := weiboUserURL(item.Author.UID); ok {
						authorTip = u
						openAuthor = func() { a.openExternalURL(u) }
					}
					a.renderAccountAvatar(c, "weibo", authorDisplay, item.Author.UID, 0, 44, false, "", openAuthor)
					ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
							if openAuthor != nil {
								authorBtn := ui.ButtonBase(c).Label("在浏览器打开微博博主").Tooltip(authorTip).Padding(0).Shrink(1).ClipX()
								col := ColorTextMain
								if authorBtn.Hovered() {
									col = ColorAccent
								}
								authorBtn.Children(func() {
									ui.Text(c, authorDisplay).FontSize(15).FontWeight(600).TextColor(col).SingleLine()
								})
								if authorBtn.Clicked() {
									openAuthor()
								}
							} else {
								ui.Text(c, authorDisplay).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
							}
							renderSiteSmallBadgeWithDot(c, "weibo", "本机微博详情站点标记")
							if isForward {
								ui.Box(c).Label("本机转发微博标记").Padding(1, 6).Radius(4).Background(ColorBgSecondary).Children(func() {
									ui.Text(c, "转发微博").FontSize(11).FontWeight(600).TextColor(ColorTextMuted).SingleLine()
								})
							}
						})
						var offlineMeta []string
						if item.PubTs > 0 {
							offlineMeta = append(offlineMeta, FormatTimestamp(item.PubTs))
						}
						if item.EditCount > 0 {
							offlineMeta = append(offlineMeta, fmt.Sprintf("已编辑 %d 次", item.EditCount))
						}
						if len(offlineMeta) > 0 {
							ui.Text(c, strings.Join(offlineMeta, " · ")).FontSize(12).TextColor(ColorTextMuted).SingleLine()
						}
					})
				})
				a.renderLibraryItemMoreMenu(c, item, 32)
			})

			if crossAccountForward {
				viaText := "由 " + firstNonEmptyStrUI(item.Via.Name, item.Via.UID) + " 转发"
				ui.Box(c).Label("本机转发来源标记").FillWidth().Children(func() {
					if viaURL, ok := weiboUserURL(item.Via.UID); ok {
						viaBtn := ui.ButtonBase(c).Label("在浏览器打开转发者主页").Tooltip(viaURL).Padding(0).Justify(ui.Start).ClipX()
						col := ColorTextMuted
						if viaBtn.Hovered() {
							col = ColorAccent
						}
						viaBtn.Children(func() {
							ui.Text(c, viaText).FontSize(12).TextColor(col).SingleLine()
						})
						if viaBtn.Clicked() {
							a.openExternalURL(viaURL)
						}
					} else {
						ui.Text(c, viaText).
							FontSize(12).
							TextColor(ColorTextMuted).
							SingleLine()
					}
				})
			}
			if body := firstNonEmptyStrUI(item.Text, item.Desc, item.Title); strings.TrimSpace(body) != "" {
				a.renderRichText(c, body, service.MapItemLinksToDTO(item.Links), richTextOptions{
					Label:      "微博正文",
					FontSize:   15,
					LineHeight: LineHeightBody,
					TextColor:  ColorTextMain,
					Site:       "weibo",
				})
			}
			if len(outerPages) > 0 {
				a.renderNotePagesGrid(c, item.ItemKey, "weibo", outerPages, true)
			}
			audioFromOrigin := false
			for _, m := range item.Media {
				if m.Role == "audio" && m.FromOrigin {
					audioFromOrigin = true
					break
				}
			}
			if hasVideo && !videoFromOrigin && !hasVideoNotePage(outerPages) {
				a.renderWeiboDetailVideoCard(c, &service.WeiboVideoDTO{
					Title:       firstNonEmptyStrUI(item.Title, "微博视频"),
					DurationSec: dur,
				}, item.ItemKey, &item, false, false, true, previewCacheAction{})
			} else if !hasVideo && !audioFromOrigin && item.Music != nil && strings.TrimSpace(item.Music.File) != "" {
				a.renderBGMBarForSite(
					c, "weibo", "wb-offline-audio:"+item.ItemKey, "",
					firstNonEmptyStrUI(item.Music.Title, item.Title, "微博音频"),
					firstNonEmptyStrUI(item.Music.Author, item.Author.Name),
					false, firstPositiveIntUI(item.Music.Duration, item.Duration),
					item.ItemKey, item.Music.File, "", "",
				)
			}
			if outerCard := libraryRichCardToWeiboDTO(item.Card); outerCard != nil {
				a.renderWeiboRichCardWithLocalCover(c, outerCard, true, item.ItemKey, findWeiboLocalCardCover(&item, false))
			}
			if item.Origin != nil {
				orig := item.Origin
				rtView := &service.WeiboPostView{
					Mid:               orig.ID,
					MblogID:           orig.MblogID,
					Author:            service.WeiboAuthorDTO{UID: orig.Author.UID, ScreenName: orig.Author.Name},
					CreatedAt:         orig.PubTs,
					Text:              orig.Text,
					Links:             service.MapItemLinksToDTO(orig.Links),
					Card:              libraryRichCardToWeiboDTO(orig.Card),
					Unavailable:       orig.Unavailable,
					UnavailableReason: orig.UnavailableReason,
					CanonicalURL:      orig.CanonicalURL,
					CacheKey:          item.ItemKey,
				}
				if videoFromOrigin && hasVideo && !hasVideoNotePage(originPages) {
					rtView.Video = &service.WeiboVideoDTO{
						Title:       firstNonEmptyStrUI(orig.Title, item.Title, "微博视频"),
						DurationSec: dur,
					}
				} else if audioFromOrigin && !hasVideo && item.Music != nil && strings.TrimSpace(item.Music.File) != "" {
					rtView.Video = &service.WeiboVideoDTO{
						Title:       firstNonEmptyStrUI(item.Music.Title, orig.Title, item.Title, "微博音频"),
						DurationSec: firstPositiveIntUI(item.Music.Duration, item.Duration),
						AudioOnly:   true,
					}
				}
				a.renderWeiboRetweetCard(c, rtView, item.ItemKey, &item, 0, false, true, previewCacheAction{})
			}
			if len(item.EditHistory) > 0 || item.EditCount > 0 {
				a.renderWeiboOfflineEditHistory(c, item)
			}
			a.renderOfflineCacheDecisionStrip(c, item)
		})
	})
}

func (a *App) loadWeiboEditHistory(mid string) {
	mid = strings.TrimSpace(mid)
	if mid == "" || a.backend == nil {
		return
	}
	a.WeiboEditHistoryError = ""
	backend := a.backend
	requestGuarded(a, "weibo-edit-history:"+mid, func() bool {
		return a.CurrentWeiboPost != nil && strings.TrimSpace(a.CurrentWeiboPost.Mid) == mid
	}, func(ctx context.Context) ([]service.WeiboEditRevisionDTO, error) {
		return backend.WeiboPostEditHistory(ctx, mid)
	}, func(revs []service.WeiboEditRevisionDTO) {
		a.WeiboEditHistoryMid = mid
		a.WeiboEditHistoryItems = revs
		a.WeiboEditHistoryError = ""
	}, func(err error) {
		a.WeiboEditHistoryMid = mid
		a.WeiboEditHistoryError = userErrorText(err)
	})
}

func weiboEditRevisionVersionBadge(version, idx, total int) string {
	if idx == 0 && total > 1 {
		return fmt.Sprintf("最新版本 · 第 %d 版", max(version, 1))
	}
	if version <= 1 {
		return "原始版本 · 第 1 版"
	}
	return fmt.Sprintf("第 %d 版", version)
}

func (a *App) renderWeiboOnlineEditHistory(c *ui.Context, post *service.WeiboPostView, itemKey string, cachedItem *library.ItemMetadata) {
	if post == nil {
		return
	}
	mid := strings.TrimSpace(post.Mid)
	pending := mid != "" && a.isPending("weibo-edit-history:"+mid)
	loadedForMid := mid != "" && a.WeiboEditHistoryMid == mid
	hasCachedRevs := cachedItem != nil && len(cachedItem.EditHistory) > 0

	editCount := post.EditCount
	if editCount <= 0 && hasCachedRevs && len(cachedItem.EditHistory) > 1 {
		editCount = len(cachedItem.EditHistory) - 1
	}

	headerTitle := "编辑历史"
	if editCount > 0 {
		headerTitle = fmt.Sprintf("已编辑 %d 次 · 编辑历史", editCount)
	}
	if loadedForMid && len(a.WeiboEditHistoryItems) > 0 {
		headerTitle = fmt.Sprintf("已编辑 %d 次（共 %d 个版本）", max(editCount, len(a.WeiboEditHistoryItems)-1), len(a.WeiboEditHistoryItems))
	} else if !a.WeiboEditHistoryExpanded && editCount > 0 {
		headerTitle = fmt.Sprintf("已编辑 %d 次 · 查看编辑历史", editCount)
	}

	ui.Column(c).
		Label("微博编辑历史区").
		FillWidth().
		Padding(10, 12).
		Radius(12).
		Background(ColorBgSecondary).
		Border(1, ColorBorder).
		Gap(10).
		ClipX().
		Children(func() {
			toggleBtn := ui.ButtonBase(c).
				Label("切换微博编辑历史").
				FillWidth().
				Padding(4, 2).
				Radius(8).
				AlignItems(ui.Center).
				Justify(ui.SpaceBetween)
			if toggleBtn.Hovered() {
				toggleBtn.Background(ColorHover)
			}
			toggleBtn.Children(func() {
				ui.Row(c).Grow(1).AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
					DrawIcon(c, "history", 15, ColorAccent, 1.75)
					ui.Text(c, headerTitle).FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				})
				ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(4).Children(func() {
					stateTxt := "展开"
					iconName := "chevron-down"
					if a.WeiboEditHistoryExpanded {
						stateTxt = "收起"
						iconName = "chevron-up"
					}
					ui.Text(c, stateTxt).FontSize(12).TextColor(ColorTextMuted).SingleLine()
					DrawIcon(c, iconName, 14, ColorTextMuted, 1.8)
				})
			})
			if toggleBtn.Clicked() {
				a.WeiboEditHistoryExpanded = !a.WeiboEditHistoryExpanded
				if a.WeiboEditHistoryExpanded && post.EditCount > 0 && mid != "" && (!loadedForMid || (len(a.WeiboEditHistoryItems) == 0 && a.WeiboEditHistoryError != "")) && !pending {
					a.loadWeiboEditHistory(mid)
				}
			}

			if !a.WeiboEditHistoryExpanded {
				return
			}

			if pending {
				ui.Text(c, "正在加载编辑历史…").FontSize(12).TextColor(ColorTextMuted).SingleLine()
				return
			}

			if loadedForMid && a.WeiboEditHistoryError != "" {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
					ui.Text(c, "加载编辑历史失败："+a.WeiboEditHistoryError).FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorWarnText).MaxLines(2).Grow(1)
					if OutlinePillButton(c, "重试", "重试加载微博编辑历史").Clicked() && mid != "" {
						a.loadWeiboEditHistory(mid)
					}
				})
				if hasCachedRevs {
					ui.Text(c, "以下为本机已缓存的编辑历史：").FontSize(12).TextColor(ColorTextMuted).SingleLine()
					a.renderWeiboOfflineEditRevisionCards(c, *cachedItem)
				}
				return
			}

			if loadedForMid && len(a.WeiboEditHistoryItems) > 0 {
				revs := a.WeiboEditHistoryItems
				for idx, rev := range revs {
					badge := weiboEditRevisionVersionBadge(rev.Version, idx, len(revs))
					ui.Column(c.Key(fmt.Sprintf("wb-eh-%d-%d", rev.Version, idx))).
						Label(fmt.Sprintf("编辑历史版本 %d", rev.Version)).
						FillWidth().
						Padding(10, 12).
						Radius(10).
						Background(ColorBgMain).
						Border(1, ColorBorder).
						Gap(6).
						ClipX().
						Children(func() {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
								ui.Box(c).Padding(2, 7).Radius(4).Background(ColorAccentBg).Shrink(0).Children(func() {
									ui.Text(c, badge).FontSize(11).FontWeight(600).TextColor(ColorAccent).SingleLine()
								})
								if rev.EditTs > 0 {
									ui.Text(c, FormatTimestamp(rev.EditTs)).FontSize(11).TextColor(ColorTextMuted).SingleLine()
								}
							})
							if txt := strings.TrimSpace(rev.Text); txt != "" {
								a.renderRichText(c, txt, rev.Links, richTextOptions{
									Label:      fmt.Sprintf("编辑历史第 %d 版正文", rev.Version),
									FontSize:   13.5,
									LineHeight: LineHeightBody,
									TextColor:  ColorTextMain,
									Site:       "weibo",
								})
							}
							if len(rev.Images) > 0 {
								pages := weiboMediaItemsToRenderPages(rev.Images, false)
								if len(pages) > 0 {
									a.renderWeiboEditRevisionThumbs(c, itemKey, rev.Version, pages)
								}
							}
						})
				}
				return
			}

			if hasCachedRevs {
				ui.Text(c, "以下为本机已缓存的编辑历史：").FontSize(12).TextColor(ColorTextMuted).SingleLine()
				a.renderWeiboOfflineEditRevisionCards(c, *cachedItem)
				return
			}

			if loadedForMid {
				ui.Text(c, "源站未返回更早的编辑记录").FontSize(12).TextColor(ColorTextMuted).SingleLine()
			}
		})
}

func (a *App) renderWeiboOfflineEditHistory(c *ui.Context, item library.ItemMetadata) {
	if len(item.EditHistory) == 0 {
		if item.EditCount > 0 {
			ui.Row(c).
				Label("本机微博编辑历史提示").
				FillWidth().
				Padding(8, 12).
				Radius(8).
				Background(ColorBgSecondary).
				AlignItems(ui.Center).
				Gap(6).
				ClipX().
				Children(func() {
					DrawIcon(c, "history", 14, ColorTextMuted, 1.75)
					ui.Text(c, fmt.Sprintf("已编辑 %d 次（本机未缓存历史版本）", item.EditCount)).FontSize(12).TextColor(ColorTextMuted).SingleLine()
				})
		}
		return
	}

	if a.WeiboOfflineEditHistoryKey != item.ItemKey {
		a.WeiboOfflineEditHistoryKey = item.ItemKey
		a.WeiboOfflineEditHistoryExpanded = true
	}

	headerTitle := fmt.Sprintf("编辑历史（共 %d 个已缓存版本）", len(item.EditHistory))
	if item.EditCount > 0 {
		headerTitle = fmt.Sprintf("已编辑 %d 次 · 编辑历史（共 %d 个版本）", item.EditCount, len(item.EditHistory))
	}

	ui.Column(c).
		Label("本机微博编辑历史区").
		FillWidth().
		Padding(10, 12).
		Radius(12).
		Background(ColorBgSecondary).
		Border(1, ColorBorder).
		Gap(10).
		ClipX().
		Children(func() {
			toggleBtn := ui.ButtonBase(c).
				Label("切换本机微博编辑历史").
				FillWidth().
				Padding(4, 2).
				Radius(8).
				AlignItems(ui.Center).
				Justify(ui.SpaceBetween)
			if toggleBtn.Hovered() {
				toggleBtn.Background(ColorHover)
			}
			toggleBtn.Children(func() {
				ui.Row(c).Grow(1).AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
					DrawIcon(c, "history", 15, ColorAccent, 1.75)
					ui.Text(c, headerTitle).FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				})
				ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(4).Children(func() {
					stateTxt := "展开"
					iconName := "chevron-down"
					if a.WeiboOfflineEditHistoryExpanded {
						stateTxt = "收起"
						iconName = "chevron-up"
					}
					ui.Text(c, stateTxt).FontSize(12).TextColor(ColorTextMuted).SingleLine()
					DrawIcon(c, iconName, 14, ColorTextMuted, 1.8)
				})
			})
			if toggleBtn.Clicked() {
				a.WeiboOfflineEditHistoryExpanded = !a.WeiboOfflineEditHistoryExpanded
			}

			if !a.WeiboOfflineEditHistoryExpanded {
				return
			}
			a.renderWeiboOfflineEditRevisionCards(c, item)
		})
}

func (a *App) renderWeiboOfflineEditRevisionCards(c *ui.Context, item library.ItemMetadata) {
	mediaDims := make(map[string][2]int, len(item.Media))
	for _, mf := range item.Media {
		if mf.Path != "" && mf.Width > 0 && mf.Height > 0 {
			mediaDims[strings.ToLower(strings.TrimSpace(mf.Path))] = [2]int{mf.Width, mf.Height}
		}
	}
	revs := item.EditHistory
	for idx, rev := range revs {
		badge := weiboEditRevisionVersionBadge(rev.Version, idx, len(revs))
		ui.Column(c.Key(fmt.Sprintf("wb-off-eh-%d-%d", rev.Version, idx))).
			Label(fmt.Sprintf("本机编辑历史版本 %d", rev.Version)).
			FillWidth().
			Padding(10, 12).
			Radius(10).
			Background(ColorBgMain).
			Border(1, ColorBorder).
			Gap(6).
			ClipX().
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
					ui.Box(c).Padding(2, 7).Radius(4).Background(ColorAccentBg).Shrink(0).Children(func() {
						ui.Text(c, badge).FontSize(11).FontWeight(600).TextColor(ColorAccent).SingleLine()
					})
					if rev.EditTs > 0 {
						ui.Text(c, FormatTimestamp(rev.EditTs)).FontSize(11).TextColor(ColorTextMuted).SingleLine()
					}
				})
				if txt := strings.TrimSpace(rev.Text); txt != "" {
					a.renderRichText(c, txt, service.MapItemLinksToDTO(rev.Links), richTextOptions{
						Label:      fmt.Sprintf("本机编辑历史第 %d 版正文", rev.Version),
						FontSize:   13.5,
						LineHeight: LineHeightBody,
						TextColor:  ColorTextMain,
						Site:       "weibo",
					})
				}
				if len(rev.MediaPaths) > 0 {
					pages := make([]douyinNoteRenderPage, 0, len(rev.MediaPaths))
					for pi, rel := range rev.MediaPaths {
						rel = strings.TrimSpace(rel)
						if rel == "" {
							continue
						}
						dims := mediaDims[strings.ToLower(rel)]
						pages = append(pages, douyinNoteRenderPage{
							Index:    pi + 1,
							Kind:     "image",
							IsGIF:    isWeiboGIFURL(rel),
							ImageRel: rel,
							Width:    dims[0],
							Height:   dims[1],
						})
					}
					if len(pages) > 0 {
						a.renderWeiboEditRevisionThumbs(c, item.ItemKey, rev.Version, pages)
					}
				}
			})
	}
}

func (a *App) renderWeiboEditRevisionThumbs(c *ui.Context, itemKey string, version int, pages []douyinNoteRenderPage) {
	if len(pages) == 0 {
		return
	}
	ui.Row(c).FillWidth().Wrap().Gap(6).ClipX().Children(func() {
		for idx, pg := range pages {
			pageIdx := idx
			item := pg
			var bmp *ui.Bitmap
			if item.ImageRel != "" {
				bmp = a.lookupLocalBitmap(itemKey, item.ImageRel)
			}
			if bmp == nil && item.ImageURL != "" {
				bmp = a.lookupRemoteBitmapWithFallbacks(item.ImageURL, item.FallbackImageURLs)
			}
			tile := ui.ButtonBase(c.Key(fmt.Sprintf("eh-img-%d-%d", version, pageIdx))).
				Label(fmt.Sprintf("查看编辑历史第 %d 版图片 %d", version, pageIdx+1)).
				Size(56, 56).
				Radius(8).
				Clip().
				Background(ColorBgSecondary).
				Border(1, ColorBorder).
				Shrink(0)
			tile.Children(func() {
				if bmp != nil {
					ui.Image(c, bmp).Absolute().Left(0).Top(0).Right(0).Bottom(0).Fit(ui.Cover)
				}
				if item.IsGIF {
					ui.Box(c).Absolute().Left(4).Top(4).Padding(1, 4).Radius(3).Background(ui.RGBA(0, 0, 0, 0.62)).Children(func() {
						ui.Text(c, "GIF").FontSize(9).FontWeight(600).TextColor(ColorWhite).SingleLine()
					})
				}
			})
			if tile.Clicked() {
				a.openNotePagesViewer(itemKey, "weibo", pages, pageIdx)
			}
		}
	})
}

func weiboPostLinksUI(p *service.WeiboPostView, cached *library.ItemMetadata, fromOrigin bool) []service.TextLinkDTO {
	if p != nil && len(p.Links) > 0 {
		return p.Links
	}
	if cached != nil {
		if fromOrigin {
			if cached.Origin != nil && len(cached.Origin.Links) > 0 {
				return service.MapItemLinksToDTO(cached.Origin.Links)
			}
		} else if len(cached.Links) > 0 {
			return service.MapItemLinksToDTO(cached.Links)
		}
	}
	return nil
}
