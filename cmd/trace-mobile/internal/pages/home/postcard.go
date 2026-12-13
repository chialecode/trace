package home

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"trace.invalid/trace/cmd/trace-mobile/internal/mediaview"
	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"github.com/egoist/mygo/ui"
)

const (
	xThreadMaxInline        = 4
	xThreadCollapsedPreview = 3
)

type mobileThreadPart struct {
	ID      string
	PubTs   int64
	Text    string
	Links   []companionapi.TextLink
	Images  []mediaview.ImageItem
	Videos  []mobileThreadVideo
	Origin  *companionapi.ItemOriginDTO
	IsFocal bool
}

type mobileThreadVideo struct {
	Title        string
	CoverRelPath string
	DurationSec  int
	QualitySpec  string
	Req          mediaview.VideoRequest
}

func (p *Page) renderPostCard(c *ui.Context, h pagekit.Host, item companionapi.FeedItem, inSubView bool) {
	if parts, focalIdx, origMedia, nestedMedia, ok := resolveMobileFeedThreadMedia(item); ok {
		p.renderThreadPostCard(c, h, item, inSubView, parts, focalIdx, origMedia, nestedMedia)
		return
	}

	outerMedia, origMedia, nestedMedia, outerVidReq, hasOuterVideo := splitFeedMediaByOrigin(item)

	ui.Column(c).
		FillWidth().
		Background(theme.ColorBgMain).
		Padding(14, 14).
		Gap(10).
		BorderWidth(0, 0, 1, 0).
		Border(1, theme.ColorBorder).
		Children(func() {
			// 1. Author row (avatar, name + accent subName, time · site · type).
			p.renderPostAuthorRow(c, h, item, inSubView)

			// 1b. Concise reply context hint above body when replying to another post (DEC-091).
			p.renderMobileReplyHint(c, h, item.InReplyTo, nil, 12)

			// 2. Title (when distinct from body text) and body text with expand/collapse + clickable links.
			p.renderPostTextWithVideo(c, h, item, hasOuterVideo || len(outerMedia.Videos) > 0)

			// 3. Outer images / NotePages gallery.
			if len(outerMedia.Images) > 0 {
				p.renderPostImages(c, h, outerMedia.Images)
			}

			// 4. Outer video / Live recording cover card (horizontal compact layout, fits 360dp).
			if hasOuterVideo {
				p.renderPostVideoCard(c, h, item, outerVidReq)
			}
			for vi, vid := range outerMedia.Videos {
				p.renderCompactThreadVideoCard(c, h, item.ItemKey, vid, vi)
			}

			// 5. Douyin note music strip.
			if item.Music != nil && (item.Music.Title != "" || item.Music.Author != "") {
				p.renderMusicBar(c, h, item.Music)
			}

			// 6. Forward / Quoted Origin box (with layer-attributed media).
			if item.Origin != nil {
				p.renderOriginBox(c, h, item.ItemKey, item.Site, item.Origin, origMedia, nestedMedia)
			}

			// 7. Non-media rich card summary (read-only, no cache button).
			if item.Card != nil {
				p.renderRichCard(c, h, item.Card)
			}
		})
}

func (p *Page) renderThreadPostCard(
	c *ui.Context,
	h pagekit.Host,
	item companionapi.FeedItem,
	inSubView bool,
	parts []mobileThreadPart,
	focalIdx int,
	origMedia mobileOriginMedia,
	nestedMedia mobileOriginMedia,
) {
	now := p.nowFn()
	siteTxt := mediaview.SiteLabel(item.Site)
	typeTxt := postTypeLabel(item)
	canOpenSub := !inSubView && item.SubID != ""
	authorName := firstNonEmpty(item.AuthorName, item.AuthorUID, "未知用户")
	authorHandle := strings.TrimPrefix(strings.TrimSpace(item.AuthorUniqueID), "@")

	key := firstNonEmpty(item.FeedKey, item.ItemKey)
	expandKey := "thread:" + key
	p.mu.Lock()
	expanded := p.expandedPosts[expandKey]
	p.mu.Unlock()

	visibleParts := parts
	hiddenCount := 0
	if len(parts) > xThreadMaxInline && !expanded {
		visibleParts = parts[:xThreadCollapsedPreview]
		hiddenCount = len(parts) - xThreadCollapsedPreview
	}

	threadIDs := make([]string, 0, len(parts))
	for _, pt := range parts {
		if id := strings.TrimSpace(pt.ID); id != "" {
			threadIDs = append(threadIDs, id)
		}
	}

	ui.Column(c).
		Label("X自回复串卡片 "+key).
		FillWidth().
		Background(theme.ColorBgMain).
		Padding(14, 14).
		Gap(0).
		BorderWidth(0, 0, 1, 0).
		Border(1, theme.ColorBorder).
		ClipX().
		Children(func() {
			for idx, part := range visibleParts {
				tp := part
				isFirst := idx == 0
				isLastVisible := idx == len(visibleParts)-1
				hasLineBelow := !isLastVisible || hiddenCount > 0
				bottomPad := float32(0)
				if !isLastVisible {
					bottomPad = 12
				} else if hiddenCount > 0 {
					bottomPad = 8
				}

				ui.Row(c.Key(idx)).
					Label(fmt.Sprintf("X串节点 %d", idx+1)).
					FillWidth().
					Gap(10).
					AlignItems(ui.Stretch).
					ClipX().
					Children(func() {
						// Left avatar column (36dp circular avatar + 2px vertical connector when not last).
						ui.Column(c).Width(36).Shrink(0).AlignItems(ui.Center).Children(func() {
							av := ui.Box(c).Shrink(0)
							av.Children(func() {
								p.renderCircleAvatar(c, h, item.AuthorAvatarPath, authorName, item.AuthorUID+authorName, 36)
							})
							if canOpenSub {
								if isFirst {
									av.Label("打开订阅 " + firstNonEmpty(item.SubName, authorName))
								}
								if av.Clicked() {
									p.openSubscription(h, item.SubID, firstNonEmpty(item.SubName, authorName), item.AuthorAvatarPath, item.PubTs)
								}
							}
							if hasLineBelow {
								renderMobileThreadConnector(c, 36, fmt.Sprintf("X串连线 %d", idx+1))
							}
						})

						// Right content column (fits 360dp cleanly via Grow(1).Basis(0).ClipX()).
						ui.Column(c).Grow(1).Basis(0).Gap(6).Padding(0, 0, bottomPad, 0).ClipX().Children(func() {
							if isFirst {
								pubTs := tp.PubTs
								if pubTs <= 0 {
									pubTs = item.PubTs
								}
								handleClicked := false
								header := ui.Column(c).FillWidth().Gap(2).ClipX()
								header.Children(func() {
									ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).ClipX().Children(func() {
										ui.Text(c, authorName).FontSize(14).FontWeight(600).TextColor(theme.ColorTextMain).SingleLine()
										if authorHandle != "" {
											if p.renderMobileXHandleLink(c, h, authorHandle, 12, "打开X主页 @"+authorHandle) {
												handleClicked = true
											}
										}
										if item.SubName != "" && item.SubName != authorName {
											ui.Text(c, item.SubName).FontSize(12).FontWeight(500).TextColor(theme.ColorAccent).SingleLine().Shrink(1)
										}
									})
									metaParts := make([]string, 0, 3)
									if t := mediaview.FormatPubTime(pubTs, now); t != "" {
										metaParts = append(metaParts, t)
									}
									if siteTxt != "" {
										metaParts = append(metaParts, siteTxt)
									}
									if typeTxt != "" {
										metaParts = append(metaParts, typeTxt)
									}
									if len(metaParts) > 0 {
										ui.Text(c, strings.Join(metaParts, " · ")).FontSize(12).TextColor(theme.ColorTextMuted).SingleLine()
									}
								})
								if canOpenSub && header.Clicked() && !handleClicked {
									p.openSubscription(h, item.SubID, firstNonEmpty(item.SubName, authorName), item.AuthorAvatarPath, item.PubTs)
								}
							} else {
								ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).ClipX().Children(func() {
									ui.Text(c, authorName).FontSize(13).FontWeight(600).TextColor(theme.ColorTextMain).SingleLine()
									if authorHandle != "" {
										p.renderMobileXHandleLink(c, h, authorHandle, 12, fmt.Sprintf("打开X串主页 %d @%s", idx+1, authorHandle))
									}
									if t := mediaview.FormatPubTime(tp.PubTs, now); t != "" {
										ui.Text(c, "· "+t).FontSize(12).TextColor(theme.ColorTextMuted).SingleLine().Shrink(0)
									}
								})
							}

							if isFirst {
								p.renderMobileReplyHint(c, h, item.InReplyTo, threadIDs, 12)
							}
							if body := strings.TrimSpace(tp.Text); body != "" {
								p.renderSegmentText(c, h, item.Site, fmt.Sprintf("%s:part:%d", key, idx), body, tp.Links)
							}
							if len(tp.Images) > 0 {
								p.renderPostImages(c, h, tp.Images)
							}
							for vi, vid := range tp.Videos {
								p.renderCompactThreadVideoCard(c, h, item.ItemKey, vid, vi)
							}

							if idx == focalIdx {
								if item.Origin != nil {
									p.renderOriginBox(c, h, item.ItemKey, item.Site, item.Origin, origMedia, nestedMedia)
								}
								if item.Card != nil {
									p.renderRichCard(c, h, item.Card)
								}
							} else if tp.Origin != nil && !sameOriginDTO(tp.Origin, item.Origin) {
								p.renderOriginBox(c, h, item.ItemKey, item.Site, tp.Origin, mobileOriginMedia{}, mobileOriginMedia{})
							}
						})
					})
			}

			if hiddenCount > 0 {
				ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).ClipX().Children(func() {
					renderMobileThreadDots(c, 36)
					btn := ui.Button(c, "").
						Label("展开自回复串 "+key).
						Background(ui.Color{}).
						Padding(4, 0).
						AlignSelf(ui.Start)
					btn.Children(func() {
						ui.Text(c, fmt.Sprintf("展开其余 %d 条自回复", hiddenCount)).
							FontSize(13).FontWeight(600).TextColor(theme.ColorAccent).SingleLine()
					})
					if btn.Clicked() {
						p.mu.Lock()
						p.expandedPosts[expandKey] = true
						p.mu.Unlock()
					}
				})
			} else if len(parts) > xThreadMaxInline && expanded {
				ui.Row(c).FillWidth().Padding(6, 0, 0, 46).AlignItems(ui.Center).ClipX().Children(func() {
					btn := ui.Button(c, "").
						Label("收起自回复串 "+key).
						Background(ui.Color{}).
						Padding(2, 0).
						AlignSelf(ui.Start)
					btn.Children(func() {
						ui.Text(c, "收起自回复串").
							FontSize(13).FontWeight(600).TextColor(theme.ColorAccent).SingleLine()
					})
					if btn.Clicked() {
						p.mu.Lock()
						p.expandedPosts[expandKey] = false
						p.mu.Unlock()
					}
				})
			}
		})
}

func renderMobileThreadConnector(c *ui.Context, colWidth float32, label string) {
	box := ui.Box(c).
		Width(colWidth).
		Grow(1).
		MinHeight(14).
		Shrink(0).
		Draw(func(p *ui.Painter, r ui.Rect) {
			lineTop := r.Y + 4
			lineH := r.H - 8
			if lineH > 2 {
				p.Fill(ui.Rect{
					X: r.X + (r.W-2)/2,
					Y: lineTop,
					W: 2,
					H: lineH,
				}, theme.ColorBorderStrong, 1)
			}
		})
	if label != "" {
		box.Label(label)
	}
}

func renderMobileThreadDots(c *ui.Context, colWidth float32) {
	ui.Box(c).
		Width(colWidth).
		Height(20).
		Shrink(0).
		Draw(func(p *ui.Painter, r ui.Rect) {
			cx := r.X + r.W/2
			for i := 0; i < 3; i++ {
				cy := r.Y + 3 + float32(i)*5.5
				p.Fill(ui.Rect{X: cx - 1.5, Y: cy, W: 3, H: 3}, theme.ColorBorderStrong, 1.5)
			}
		})
}

func (p *Page) renderSegmentText(c *ui.Context, h pagekit.Host, siteID, expandKey, body string, rawLinks []companionapi.TextLink) {
	p.mu.Lock()
	expanded := p.expandedPosts[expandKey]
	p.mu.Unlock()

	isLong := utf8.RuneCountInString(body) > 180 || strings.Count(body, "\n") >= 6
	el := ui.Text(c, body).FontSize(14).LineHeight(theme.LineHeightBody).TextColor(theme.ColorTextMain)
	if isLong && !expanded {
		el.MaxLines(6)
	}
	if isLong {
		lbl := "展开"
		if expanded {
			lbl = "收起"
		}
		toggleBtn := ui.Button(c, "").
			Label(lbl+"正文").
			Background(ui.Color{}).
			Padding(2, 0).
			AlignSelf(ui.Start)
		toggleBtn.Children(func() {
			ui.Text(c, lbl).FontSize(13).FontWeight(500).TextColor(theme.ColorAccent)
		})
		if toggleBtn.Clicked() {
			p.mu.Lock()
			p.expandedPosts[expandKey] = !expanded
			p.mu.Unlock()
		}
	}
	if links := mediaview.ExtractLinksForSite(siteID, body, rawLinks); len(links) > 0 {
		p.renderExternalLinks(c, h, links)
	}
}

func (p *Page) renderCompactThreadVideoCard(c *ui.Context, h pagekit.Host, itemKey string, vid mobileThreadVideo, idx int) {
	p.renderCompactThreadVideoCardSized(c, h, itemKey, vid, idx, false)
}

func (p *Page) renderCompactThreadVideoCardSized(c *ui.Context, h pagekit.Host, itemKey string, vid mobileThreadVideo, idx int, compact bool) {
	var coverSrc ui.ImageSource
	if vid.CoverRelPath != "" {
		coverSrc, _, _ = p.loader.GetOrLoad(h, mediaview.MediaThumbPath(itemKey, vid.CoverRelPath))
	}
	durTxt := mediaview.FormatDuration(vid.DurationSec)
	cardTitle := firstNonEmpty(vid.Title, "X 视频")
	thumbW, thumbH := float32(112), float32(63)
	playSize, playIcon := float32(26), float32(12)
	if compact {
		thumbW, thumbH = 96, 54
		playSize, playIcon = 24, 11
	}

	card := ui.Row(c.Key("tv-"+fmt.Sprint(idx))).
		FillWidth().
		Padding(8, 8).
		Gap(10).
		Radius(10).
		Background(theme.ColorBgMain).
		Border(1, theme.ColorBorder).
		AlignItems(ui.Center).
		ClipX().
		Label("播放 " + cardTitle)
	card.Children(func() {
		ui.Box(c).
			Size(thumbW, thumbH).
			Radius(8).
			Clip().
			Shrink(0).
			Background(theme.ColorBgSecondary).
			Justify(ui.Center).
			AlignItems(ui.Center).
			Children(func() {
				if coverSrc != nil {
					ui.Image(c, coverSrc).Fit(ui.Cover).Absolute().Top(0).Left(0).Right(0).Bottom(0)
				}
				ui.Box(c).
					Size(playSize, playSize).Radius(playSize / 2).ZIndex(2).
					Background(ui.RGBA(0, 0, 0, 0.55)).
					Justify(ui.Center).AlignItems(ui.Center).
					Children(func() {
						mediaview.DrawIcon(c, "play", playIcon, theme.ColorWhite, 1.8)
					})
				if durTxt != "" {
					ui.Box(c).
						Absolute().Right(4).Bottom(4).ZIndex(2).
						Padding(1, 4).Radius(4).
						Background(ui.RGBA(0, 0, 0, 0.7)).
						Children(func() {
							ui.Text(c, durTxt).FontSize(10).FontWeight(500).TextColor(theme.ColorWhite).SingleLine()
						})
				}
			})

		ui.Column(c).Grow(1).Basis(0).Gap(3).ClipX().Children(func() {
			ui.Text(c, cardTitle).FontSize(13).FontWeight(600).LineHeight(theme.LineHeightHeading).TextColor(theme.ColorTextMain).MaxLines(2)
			if vid.QualitySpec != "" {
				ui.Text(c, vid.QualitySpec).FontSize(11).TextColor(theme.ColorTextMuted).SingleLine()
			}
		})
	})
	if card.Clicked() {
		p.triggerOpenVideo(h, vid.Req)
	}
}

func extractMobileRawID(id, itemKey string) string {
	if key := strings.TrimSpace(itemKey); key != "" {
		if first := strings.IndexByte(key, ':'); first >= 0 {
			rest := key[first+1:]
			if second := strings.IndexByte(rest, ':'); second >= 0 {
				if tail := strings.TrimSpace(rest[second+1:]); tail != "" {
					return tail
				}
			}
		}
	}
	s := strings.TrimSpace(id)
	s = strings.TrimPrefix(s, "dynamic:")
	s = strings.TrimPrefix(s, "video:")
	return strings.TrimSpace(s)
}

func stripMobileThreadSuffix(base string, conts []companionapi.ThreadPartDTO) string {
	cur := strings.TrimSpace(base)
	if cur == "" || len(conts) == 0 {
		return cur
	}
	for i := len(conts) - 1; i >= 0; i-- {
		seg := strings.TrimSpace(conts[i].Text)
		if seg == "" {
			continue
		}
		if strings.HasSuffix(cur, "\n\n"+seg) {
			cur = strings.TrimSpace(strings.TrimSuffix(cur, "\n\n"+seg))
		}
	}
	return cur
}

func joinMobileThreadTexts(parts []companionapi.ThreadPartDTO) string {
	var segs []string
	for _, tp := range parts {
		if t := strings.TrimSpace(tp.Text); t != "" {
			segs = append(segs, t)
		}
	}
	return strings.Join(segs, "\n\n")
}

func resolveMobileFeedThread(item companionapi.FeedItem) ([]mobileThreadPart, int, []mediaview.ImageItem, bool) {
	parts, focalIdx, origMedia, _, ok := resolveMobileFeedThreadMedia(item)
	return parts, focalIdx, origMedia.Images, ok
}

func resolveMobileFeedThreadMedia(item companionapi.FeedItem) ([]mobileThreadPart, int, mobileOriginMedia, mobileOriginMedia, bool) {
	if !strings.EqualFold(strings.TrimSpace(item.Site), "x") || len(item.Thread) == 0 {
		return nil, -1, mobileOriginMedia{}, mobileOriginMedia{}, false
	}

	rawID := extractMobileRawID("", item.ItemKey)
	rawSegs := make([]companionapi.ThreadPartDTO, 0, len(item.Thread))
	for _, seg := range item.Thread {
		if strings.TrimSpace(seg.ID) == "" && strings.TrimSpace(seg.Text) == "" && len(seg.Links) == 0 && len(seg.MediaIndexes) == 0 && seg.Origin == nil {
			continue
		}
		rawSegs = append(rawSegs, seg)
	}
	if len(rawSegs) == 0 {
		return nil, -1, mobileOriginMedia{}, mobileOriginMedia{}, false
	}

	focalIdx := -1
	if rawID != "" {
		for i, seg := range rawSegs {
			if strings.TrimSpace(seg.ID) == rawID {
				focalIdx = i
				break
			}
		}
	}

	var segments []companionapi.ThreadPartDTO
	if focalIdx >= 0 {
		if len(rawSegs) < 2 {
			return nil, -1, mobileOriginMedia{}, mobileOriginMedia{}, false
		}
		segments = rawSegs
	} else if len(rawSegs) >= 2 && strings.TrimSpace(item.Text) != "" && strings.TrimSpace(item.Text) == joinMobileThreadTexts(rawSegs) {
		segments = rawSegs
		focalIdx = 0
	} else {
		focalText := stripMobileThreadSuffix(firstNonEmpty(item.Text, item.Desc, item.Title), rawSegs)
		focalSeg := companionapi.ThreadPartDTO{
			ID:    rawID,
			PubTs: item.PubTs,
			Text:  focalText,
			Links: item.Links,
		}
		segments = make([]companionapi.ThreadPartDTO, 0, 1+len(rawSegs))
		segments = append(segments, focalSeg)
		segments = append(segments, rawSegs...)
		focalIdx = 0
	}
	if len(segments) < 2 {
		return nil, -1, mobileOriginMedia{}, mobileOriginMedia{}, false
	}

	hasOrigin, hasNested := feedOriginAvailability(item)
	hasFromOrigin := item.Origin != nil && (item.Origin.VideoFromOrigin || item.Origin.VideoFromNestedOrigin)
	if !hasFromOrigin {
		for _, np := range item.NotePages {
			if np.FromOrigin || np.FromNestedOrigin {
				hasFromOrigin = true
				break
			}
		}
	}
	if !hasFromOrigin {
		for _, im := range item.Images {
			if im.FromOrigin || im.FromNestedOrigin {
				hasFromOrigin = true
				break
			}
		}
	}

	outerPageByIdx := make(map[int]companionapi.NotePageDTO)
	var outerPageKeys []int
	var origMedia, nestedMedia mobileOriginMedia
	seenOrigImg := make(map[string]bool)
	appendOriginImage := func(dst *mobileOriginMedia, img mediaview.ImageItem) {
		if img.RelPath == "" || seenOrigImg[img.RelPath] {
			return
		}
		seenOrigImg[img.RelPath] = true
		dst.Images = append(dst.Images, img)
	}
	originBucket := func(fromOrigin, fromNested bool) (*mobileOriginMedia, string) {
		if fromNested {
			if hasNested {
				return &nestedMedia, firstNonEmpty(item.Origin.Origin.Title, item.Origin.Origin.Text)
			}
			if hasOrigin {
				return &origMedia, firstNonEmpty(item.Origin.Title, item.Origin.Text)
			}
			return nil, ""
		}
		if fromOrigin && hasOrigin {
			return &origMedia, firstNonEmpty(item.Origin.Title, item.Origin.Text)
		}
		return nil, ""
	}
	notePageVideos := make(map[string]bool)

	for i, np := range item.NotePages {
		if np.Video != "" {
			notePageVideos[np.Video] = true
		}
		if hasFromOrigin && (np.FromOrigin || np.FromNestedOrigin) {
			if dst, titleHint := originBucket(np.FromOrigin, np.FromNestedOrigin); dst != nil {
				isGIF := np.GIF || strings.EqualFold(np.Kind, "gif")
				if np.Video != "" && !isGIF {
					dst.Videos = append(dst.Videos, notePageToMobileVideo(item, titleHint, np))
				} else if rel := firstNonEmpty(np.Image, np.Cover); rel != "" {
					motion := np.Motion
					if motion == "" && isGIF && np.Video != "" {
						motion = np.Video
					}
					appendOriginImage(dst, mediaview.ImageItem{
						ItemKey:            item.ItemKey,
						RelPath:            rel,
						NoWatermarkRelPath: np.NoWatermark,
						MotionRelPath:      motion,
						GIF:                isGIF,
						Width:              np.Width,
						Height:             np.Height,
					})
				}
				continue
			}
		}
		idx := np.Index
		if idx <= 0 {
			idx = i + 1
		}
		if _, exists := outerPageByIdx[idx]; !exists {
			outerPageByIdx[idx] = np
			outerPageKeys = append(outerPageKeys, idx)
		}
	}

	var outerImages []mediaview.ImageItem
	if len(item.NotePages) == 0 {
		for _, im := range item.Images {
			if im.Path == "" {
				continue
			}
			img := mediaview.ImageItem{
				ItemKey:            item.ItemKey,
				RelPath:            im.Path,
				NoWatermarkRelPath: im.NoWatermark,
				MotionRelPath:      im.Motion,
				GIF:                im.GIF,
				Width:              im.Width,
				Height:             im.Height,
			}
			if hasFromOrigin && (im.FromOrigin || im.FromNestedOrigin) {
				if dst, _ := originBucket(im.FromOrigin, im.FromNestedOrigin); dst != nil {
					appendOriginImage(dst, img)
					continue
				}
			}
			outerImages = append(outerImages, img)
		}
	}

	zeroBasedImages := false
	if len(outerPageKeys) == 0 && len(outerImages) > 0 {
		for _, seg := range segments {
			for _, mi := range seg.MediaIndexes {
				if mi == 0 {
					zeroBasedImages = true
					break
				}
			}
			if zeroBasedImages {
				break
			}
		}
	}

	attachNotePage := func(dst *mobileThreadPart, np companionapi.NotePageDTO) {
		isGIF := np.GIF || strings.EqualFold(np.Kind, "gif")
		if np.Video != "" && !isGIF {
			dst.Videos = append(dst.Videos, notePageToMobileVideo(item, dst.Text, np))
			return
		}
		if rel := firstNonEmpty(np.Image, np.Cover); rel != "" {
			motion := np.Motion
			if motion == "" && isGIF && np.Video != "" {
				motion = np.Video
			}
			dst.Images = append(dst.Images, mediaview.ImageItem{
				ItemKey:            item.ItemKey,
				RelPath:            rel,
				NoWatermarkRelPath: np.NoWatermark,
				MotionRelPath:      motion,
				GIF:                isGIF,
				Width:              np.Width,
				Height:             np.Height,
			})
		}
	}

	claimedPages := make(map[int]bool)
	claimedImages := make(map[int]bool)
	parts := make([]mobileThreadPart, len(segments))

	for i, seg := range segments {
		isFocal := i == focalIdx
		pubTs := seg.PubTs
		if pubTs <= 0 && isFocal {
			pubTs = item.PubTs
		}
		links := seg.Links
		if len(links) == 0 && isFocal && len(item.Links) > 0 {
			links = item.Links
		}
		parts[i] = mobileThreadPart{
			ID:      strings.TrimSpace(seg.ID),
			PubTs:   pubTs,
			Text:    strings.TrimSpace(seg.Text),
			Links:   links,
			Origin:  seg.Origin,
			IsFocal: isFocal,
		}
		if len(outerPageKeys) > 0 {
			for _, mi := range seg.MediaIndexes {
				if np, ok := outerPageByIdx[mi]; ok && !claimedPages[mi] {
					attachNotePage(&parts[i], np)
					claimedPages[mi] = true
				}
			}
		} else if len(outerImages) > 0 {
			for _, mi := range seg.MediaIndexes {
				imgIdx := mi - 1
				if zeroBasedImages {
					imgIdx = mi
				}
				if imgIdx >= 0 && imgIdx < len(outerImages) && !claimedImages[imgIdx] {
					parts[i].Images = append(parts[i].Images, outerImages[imgIdx])
					claimedImages[imgIdx] = true
				}
			}
		}
	}

	// Attach unclaimed outer media to focal.
	if len(outerPageKeys) > 0 {
		for _, idx := range outerPageKeys {
			if !claimedPages[idx] {
				attachNotePage(&parts[focalIdx], outerPageByIdx[idx])
			}
		}
	} else if len(outerImages) > 0 {
		for i, img := range outerImages {
			if !claimedImages[i] {
				parts[focalIdx].Images = append(parts[focalIdx].Images, img)
			}
		}
	}

	// Single non-NotePage video: route to nested origin, origin, or focal part.
	if item.VideoRelPath != "" && !notePageVideos[item.VideoRelPath] {
		nestedOwnsVideo := item.Origin != nil && item.Origin.VideoFromNestedOrigin
		originOwnsVideo := item.Origin != nil && item.Origin.VideoFromOrigin
		switch {
		case nestedOwnsVideo && hasNested:
			title := firstNonEmpty(item.Origin.Origin.Title, "X 视频")
			nestedMedia.Videos = append(nestedMedia.Videos, standaloneFeedVideoEntry(item, title, firstNonEmpty(item.Origin.Origin.Title, item.Origin.Origin.Text)))
		case (nestedOwnsVideo || originOwnsVideo) && hasOrigin:
			title := firstNonEmpty(item.Origin.Title, "X 视频")
			origMedia.Videos = append(origMedia.Videos, standaloneFeedVideoEntry(item, title, firstNonEmpty(item.Origin.Title, item.Origin.Text)))
		case len(outerPageKeys) == 0:
			parts[focalIdx].Videos = append(parts[focalIdx].Videos, standaloneFeedVideoEntry(item, "X 视频", firstNonEmpty(parts[focalIdx].Text, item.Title, "X 视频")))
		}
	}

	return parts, focalIdx, origMedia, nestedMedia, true
}

func (p *Page) renderPostAuthorRow(c *ui.Context, h pagekit.Host, item companionapi.FeedItem, inSubView bool) {
	now := p.nowFn()
	timeTxt := mediaview.FormatPubTime(item.PubTs, now)
	siteTxt := mediaview.SiteLabel(item.Site)
	typeTxt := postTypeLabel(item)

	metaParts := make([]string, 0, 3)
	if timeTxt != "" {
		metaParts = append(metaParts, timeTxt)
	}
	if siteTxt != "" {
		metaParts = append(metaParts, siteTxt)
	}
	if typeTxt != "" {
		metaParts = append(metaParts, typeTxt)
	}

	canOpenSub := !inSubView && item.SubID != ""
	handleClicked := false
	row := ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).ClipX()
	row.Children(func() {
		p.renderCircleAvatar(c, h, item.AuthorAvatarPath, item.AuthorName, item.AuthorUID+item.AuthorName, 36)

		ui.Column(c).Grow(1).Basis(0).Gap(2).ClipX().Children(func() {
			ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).ClipX().Children(func() {
				name := item.AuthorName
				if name == "" {
					name = item.AuthorUID
				}
				ui.Text(c, name).FontSize(14).FontWeight(600).TextColor(theme.ColorTextMain).SingleLine()
				if strings.EqualFold(strings.TrimSpace(item.Site), "x") {
					if handle := strings.TrimPrefix(strings.TrimSpace(item.AuthorUniqueID), "@"); handle != "" {
						if p.renderMobileXHandleLink(c, h, handle, 12, "打开X主页 @"+handle) {
							handleClicked = true
						}
					}
				}
				if item.SubName != "" && item.SubName != item.AuthorName {
					ui.Text(c, item.SubName).FontSize(12).FontWeight(500).TextColor(theme.ColorAccent).SingleLine().Shrink(1)
				}
			})
			if len(metaParts) > 0 {
				ui.Text(c, strings.Join(metaParts, " · ")).FontSize(12).TextColor(theme.ColorTextMuted).SingleLine()
			}
		})
	})
	if canOpenSub {
		row.Label("打开订阅 " + firstNonEmpty(item.SubName, item.AuthorName))
		if row.Clicked() && !handleClicked {
			p.openSubscription(h, item.SubID, firstNonEmpty(item.SubName, item.AuthorName), item.AuthorAvatarPath, item.PubTs)
		}
	}
}

func (p *Page) renderCircleAvatar(c *ui.Context, h pagekit.Host, avatarPath, name, seed string, size float32) {
	var src ui.ImageSource
	if avatarPath != "" {
		src, _, _ = p.loader.GetOrLoad(h, avatarPath)
	}
	ui.Box(c).
		Size(size, size).
		Radius(size / 2).
		Clip().
		Shrink(0).
		Background(mediaview.AvatarPlaceholderColor(seed)).
		Justify(ui.Center).
		AlignItems(ui.Center).
		Children(func() {
			if src != nil {
				ui.Image(c, src).Fit(ui.Cover).Fill()
			} else {
				ui.Text(c, mediaview.AvatarInitial(name)).FontSize(size * 0.42).FontWeight(600).TextColor(theme.ColorWhite).SingleLine()
			}
		})
}

func (p *Page) renderPostTextWithVideo(c *ui.Context, h pagekit.Host, item companionapi.FeedItem, hasVideo bool) {
	title := strings.TrimSpace(item.Title)
	body := strings.TrimSpace(item.Text)
	if body == "" {
		body = strings.TrimSpace(item.Desc)
	}
	// Avoid duplicating title when video card already displays it, or when body equals title.
	if title != "" && title != body && !(hasVideo && item.Kind == "video") {
		ui.Text(c, title).FontSize(15).FontWeight(600).LineHeight(theme.LineHeightHeading).TextColor(theme.ColorTextMain).MaxLines(3)
	}

	if body != "" {
		key := firstNonEmpty(item.FeedKey, item.ItemKey)
		p.mu.Lock()
		expanded := p.expandedPosts[key]
		p.mu.Unlock()

		isLong := utf8.RuneCountInString(body) > 180 || strings.Count(body, "\n") >= 6
		el := ui.Text(c, body).FontSize(14).LineHeight(theme.LineHeightBody).TextColor(theme.ColorTextMain)
		if isLong && !expanded {
			el.MaxLines(6)
		}
		if isLong {
			lbl := "展开"
			if expanded {
				lbl = "收起"
			}
			toggleBtn := ui.Button(c, "").
				Label(lbl+"正文").
				Background(ui.Color{}).
				Padding(2, 0).
				AlignSelf(ui.Start)
			toggleBtn.Children(func() {
				ui.Text(c, lbl).FontSize(13).FontWeight(500).TextColor(theme.ColorAccent)
			})
			if toggleBtn.Clicked() {
				p.mu.Lock()
				p.expandedPosts[key] = !expanded
				p.mu.Unlock()
			}
		}
	}

	linkText := body
	if linkText == "" {
		linkText = title
	}
	links := mediaview.ExtractLinksForSite(item.Site, linkText, item.Links)
	if len(links) > 0 {
		p.renderExternalLinks(c, h, links)
	}
}

func (p *Page) renderExternalLinks(c *ui.Context, h pagekit.Host, links []companionapi.TextLink) {
	ui.Row(c).FillWidth().Wrap().Gap(6).Children(func() {
		for i, lnk := range links {
			u := lnk.URL
			btn := ui.Button(c.Key(i), "").
				Label("打开链接 "+lnk.Label).
				MinHeight(32).
				Padding(4, 10).
				Radius(999).
				Background(theme.ColorAccentBg).
				Justify(ui.Center).
				AlignItems(ui.Center)
			btn.Children(func() {
				ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
					mediaview.DrawIcon(c, "external-link", 12, theme.ColorAccent, 1.8)
					ui.Text(c, lnk.Label).FontSize(12).FontWeight(500).TextColor(theme.ColorAccent).SingleLine()
				})
			})
			if btn.Clicked() {
				_ = h.OpenExternal(u)
			}
		}
	})
}

func (p *Page) renderPostImages(c *ui.Context, h pagekit.Host, images []mediaview.ImageItem) {
	if len(images) == 1 {
		img := images[0]
		aspect := float32(16.0 / 9.0)
		if img.Width > 0 && img.Height > 0 {
			aspect = float32(img.Width) / float32(img.Height)
			if aspect < 0.5 {
				aspect = 0.5
			}
			if aspect > 2.4 {
				aspect = 2.4
			}
		}
		tile := ui.Box(c).
			FillWidth().
			MaxHeight(320).
			AspectRatio(aspect).
			Radius(12).
			Clip().
			Background(theme.ColorBgSecondary).
			Label("查看图片 1 / 1")
		tile.Children(func() {
			p.renderImageTileContent(c, h, img, 0)
		})
		if tile.Clicked() {
			p.triggerOpenImages(h, images, 0)
		}
		return
	}

	cols := 3
	if len(images) == 2 || len(images) == 4 {
		cols = 2
	}
	shown := len(images)
	overflow := 0
	if shown > 9 {
		overflow = shown - 9
		shown = 9
	}

	ui.Grid(c).FillWidth().Columns(cols).Gap(4).Children(func() {
		for i := 0; i < shown; i++ {
			idx := i
			img := images[idx]
			extra := 0
			if idx == shown-1 && overflow > 0 {
				extra = overflow
			}
			tile := ui.Box(c.Key(idx)).
				AspectRatio(1).
				Radius(8).
				Clip().
				Background(theme.ColorBgSecondary).
				Label(fmt.Sprintf("查看图片 %d / %d", idx+1, len(images)))
			tile.Children(func() {
				p.renderImageTileContent(c, h, img, extra)
			})
			if tile.Clicked() {
				p.triggerOpenImages(h, images, idx)
			}
		}
	})
}

func (p *Page) renderImageTileContent(c *ui.Context, h pagekit.Host, img mediaview.ImageItem, extraOverflow int) {
	thumbPath := mediaview.MediaThumbPath(img.ItemKey, img.RelPath)
	src, _, _ := p.loader.GetOrLoad(h, thumbPath)
	if src != nil {
		ui.Image(c, src).Fit(ui.Cover).Fill()
	}
	if img.MotionRelPath != "" && !img.GIF {
		ui.Box(c).
			Absolute().Top(6).Left(6).ZIndex(2).
			Padding(2, 6).Radius(4).
			Background(ui.RGBA(0, 0, 0, 0.62)).
			Children(func() {
				ui.Text(c, "实况").FontSize(10).FontWeight(600).TextColor(theme.ColorWhite).SingleLine()
			})
	} else if img.GIF {
		ui.Box(c).
			Absolute().Top(6).Left(6).ZIndex(2).
			Padding(2, 6).Radius(4).
			Background(ui.RGBA(0, 0, 0, 0.62)).
			Children(func() {
				ui.Text(c, "GIF").FontSize(10).FontWeight(600).TextColor(theme.ColorWhite).SingleLine()
			})
	}
	if extraOverflow > 0 {
		ui.Box(c).
			Absolute().Top(0).Left(0).Right(0).Bottom(0).ZIndex(3).
			Background(ui.RGBA(0, 0, 0, 0.48)).
			Justify(ui.Center).
			AlignItems(ui.Center).
			Children(func() {
				ui.Text(c, fmt.Sprintf("+%d", extraOverflow)).FontSize(20).FontWeight(700).TextColor(theme.ColorWhite)
			})
	}
}

func (p *Page) renderPostVideoCard(c *ui.Context, h pagekit.Host, item companionapi.FeedItem, req mediaview.VideoRequest) {
	coverPath := ""
	if item.CoverRelPath != "" {
		coverPath = mediaview.MediaThumbPath(item.ItemKey, item.CoverRelPath)
	}
	var coverSrc ui.ImageSource
	if coverPath != "" {
		coverSrc, _, _ = p.loader.GetOrLoad(h, coverPath)
	}
	durTxt := mediaview.FormatDuration(item.Duration)
	if durTxt == "" && len(req.Tracks) > 0 {
		durTxt = mediaview.FormatDuration(req.Tracks[0].DurationSec)
	}

	cardTitle := firstNonEmpty(item.Title, item.Text, "视频")
	if item.Kind == "live" && cardTitle == "视频" {
		cardTitle = "直播录像"
	}

	card := ui.Row(c).
		FillWidth().
		Padding(8, 8).
		Gap(10).
		Radius(12).
		Background(theme.ColorBgMain).
		Border(1, theme.ColorBorder).
		AlignItems(ui.Center).
		Label("播放 " + cardTitle)
	card.Children(func() {
		// Left 16:9 thumbnail (compact 132x74 so 360dp phone never overflows).
		ui.Box(c).
			Size(132, 74).
			Radius(8).
			Clip().
			Shrink(0).
			Background(theme.ColorBgSecondary).
			Justify(ui.Center).
			AlignItems(ui.Center).
			Children(func() {
				if coverSrc != nil {
					ui.Image(c, coverSrc).Fit(ui.Cover).Absolute().Top(0).Left(0).Right(0).Bottom(0)
				}
				ui.Box(c).
					Size(30, 30).Radius(15).ZIndex(2).
					Background(ui.RGBA(0, 0, 0, 0.55)).
					Justify(ui.Center).AlignItems(ui.Center).
					Children(func() {
						mediaview.DrawIcon(c, "play", 14, theme.ColorWhite, 1.8)
					})
				if durTxt != "" {
					ui.Box(c).
						Absolute().Right(5).Bottom(5).ZIndex(2).
						Padding(2, 5).Radius(4).
						Background(ui.RGBA(0, 0, 0, 0.7)).
						Children(func() {
							ui.Text(c, durTxt).FontSize(10).FontWeight(500).TextColor(theme.ColorWhite).SingleLine()
						})
				}
			})

		ui.Column(c).Grow(1).Basis(0).Gap(4).Children(func() {
			ui.Text(c, cardTitle).FontSize(14).FontWeight(600).LineHeight(theme.LineHeightHeading).TextColor(theme.ColorTextMain).MaxLines(2)
			if desc := strings.TrimSpace(item.Desc); desc != "" && desc != cardTitle {
				ui.Text(c, desc).FontSize(12).LineHeight(theme.LineHeightCompact).TextColor(theme.ColorTextMuted).MaxLines(2)
			}
			specParts := make([]string, 0, 3)
			if item.Kind == "live" {
				specParts = append(specParts, "直播录像")
			}
			if len(req.Tracks) > 1 {
				if item.Kind == "live" {
					specParts = append(specParts, fmt.Sprintf("%d 段", len(req.Tracks)))
				} else {
					specParts = append(specParts, fmt.Sprintf("%d P", len(req.Tracks)))
				}
			}
			if item.QualitySummary != "" {
				specParts = append(specParts, item.QualitySummary)
			}
			if len(specParts) > 0 {
				ui.Text(c, strings.Join(specParts, " · ")).FontSize(11).TextColor(theme.ColorTextMuted).SingleLine()
			}
		})
	})
	if card.Clicked() {
		p.triggerOpenVideo(h, req)
	}
}

func mobileSafePathSegment(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 256 || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' || ch == '.' {
			continue
		}
		return false
	}
	return true
}

func mobileValidXHandle(raw string) (string, bool) {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "@")
	if len(s) == 0 || len(s) > 15 {
		return "", false
	}
	hasAlnum := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') {
			hasAlnum = true
		} else if ch != '_' {
			return "", false
		}
	}
	if !hasAlnum {
		return "", false
	}
	return s, true
}

func mobileXProfileURL(handle string) (string, bool) {
	h, ok := mobileValidXHandle(handle)
	if !ok {
		return "", false
	}
	u := "https://x.com/" + h
	return u, mediaview.IsSafeExternalURL(u)
}

func mobileXStatusURL(canonicalURL, handle, statusID string) (string, bool) {
	if c := strings.TrimSpace(canonicalURL); mediaview.IsSafeExternalURL(c) {
		return c, true
	}
	sid := strings.TrimSpace(statusID)
	if !mobileSafePathSegment(sid) {
		return "", false
	}
	if h, ok := mobileValidXHandle(handle); ok {
		u := "https://x.com/" + h + "/status/" + sid
		return u, mediaview.IsSafeExternalURL(u)
	}
	u := "https://x.com/i/web/status/" + sid
	return u, mediaview.IsSafeExternalURL(u)
}

func mobileDouyinMusicURL(id string) (string, bool) {
	seg := strings.TrimSpace(id)
	if !mobileSafePathSegment(seg) {
		return "", false
	}
	u := "https://www.douyin.com/music/" + seg
	return u, mediaview.IsSafeExternalURL(u)
}

func mobileOriginPostURL(siteID, canonicalURL, postID, handle string) (string, bool) {
	if c := strings.TrimSpace(canonicalURL); mediaview.IsSafeExternalURL(c) {
		return c, true
	}
	seg := strings.TrimSpace(postID)
	if !mobileSafePathSegment(seg) {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(siteID)) {
	case "x":
		return mobileXStatusURL("", handle, seg)
	case "weibo":
		u := "https://weibo.com/detail/" + seg
		return u, mediaview.IsSafeExternalURL(u)
	case "bilibili":
		u := "https://t.bilibili.com/" + seg
		if strings.HasPrefix(strings.ToUpper(seg), "BV1") {
			u = "https://www.bilibili.com/video/" + seg
		}
		return u, mediaview.IsSafeExternalURL(u)
	case "douyin":
		u := "https://www.douyin.com/video/" + seg
		return u, mediaview.IsSafeExternalURL(u)
	default:
		return "", false
	}
}

func (p *Page) renderMobileXHandleLink(c *ui.Context, h pagekit.Host, rawHandle string, fontSize float32, label string) bool {
	trimmed := strings.TrimPrefix(strings.TrimSpace(rawHandle), "@")
	if trimmed == "" {
		return false
	}
	profURL, ok := mobileXProfileURL(trimmed)
	if !ok {
		ui.Text(c, "@"+trimmed).FontSize(fontSize).TextColor(theme.ColorTextMuted).SingleLine().Shrink(1)
		return false
	}
	btn := ui.Button(c, "").
		Label(label).
		Background(ui.Color{}).
		Padding(0).
		Shrink(1).
		ClipX()
	btn.Children(func() {
		ui.Text(c, "@"+trimmed).FontSize(fontSize).TextColor(theme.ColorAccent).SingleLine().Shrink(1)
	})
	if btn.Clicked() {
		_ = h.OpenExternal(profURL)
		return true
	}
	return false
}

func (p *Page) renderMobileReplyHint(c *ui.Context, h pagekit.Host, target *companionapi.ItemReplyTargetDTO, threadIDs []string, fontSize float32) {
	hint := formatMobileReplyHint(target, threadIDs)
	if hint == "" {
		return
	}
	sid := ""
	handle := ""
	if target != nil {
		sid = strings.TrimSpace(target.StatusID)
		handle = strings.TrimPrefix(strings.TrimSpace(target.ScreenName), "@")
	}
	statusURL, hasStatusURL := mobileXStatusURL("", handle, sid)

	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(4).ClipX().Children(func() {
		if strings.HasPrefix(hint, "回复 @") {
			if profURL, ok := mobileXProfileURL(handle); ok {
				btn := ui.Button(c, "").
					Label("回复目标 @" + handle).
					Background(ui.Color{}).
					Padding(0).
					Shrink(1).
					ClipX()
				btn.Children(func() {
					ui.Text(c, hint).FontSize(fontSize).TextColor(theme.ColorAccent).SingleLine().Shrink(1)
				})
				if btn.Clicked() {
					_ = h.OpenExternal(profURL)
				}
			} else {
				ui.Text(c, hint).FontSize(fontSize).TextColor(theme.ColorTextMuted).SingleLine().Shrink(1)
			}
			if hasStatusURL {
				ui.Text(c, "·").FontSize(fontSize).TextColor(theme.ColorTextMuted).SingleLine().Shrink(0)
				stBtn := ui.Button(c, "").
					Label("回复原帖 " + sid).
					Background(ui.Color{}).
					Padding(0).
					Shrink(0)
				stBtn.Children(func() {
					ui.Text(c, "原帖").FontSize(fontSize).TextColor(theme.ColorAccent).SingleLine()
				})
				if stBtn.Clicked() {
					_ = h.OpenExternal(statusURL)
				}
			}
			return
		}
		if hasStatusURL {
			stBtn := ui.Button(c, "").
				Label("回复原帖 " + sid).
				Background(ui.Color{}).
				Padding(0).
				Shrink(1).
				ClipX()
			stBtn.Children(func() {
				ui.Text(c, hint).FontSize(fontSize).TextColor(theme.ColorAccent).SingleLine().Shrink(1)
			})
			if stBtn.Clicked() {
				_ = h.OpenExternal(statusURL)
			}
			return
		}
		ui.Text(c, hint).FontSize(fontSize).TextColor(theme.ColorTextMuted).SingleLine()
	})
}

func (p *Page) renderMusicBar(c *ui.Context, h pagekit.Host, m *companionapi.MusicDTO) {
	label := "♪ " + m.Title
	if m.Author != "" {
		if m.Title != "" {
			label += " · " + m.Author
		} else {
			label = "♪ " + m.Author
		}
	}
	if musicURL, ok := mobileDouyinMusicURL(m.ID); ok {
		btn := ui.Button(c, "").
			Label("打开抖音配乐 "+strings.TrimSpace(m.ID)).
			FillWidth().
			Padding(6, 10).
			Radius(8).
			Background(theme.ColorBgSecondary).
			Justify(ui.SpaceBetween).
			AlignItems(ui.Center).
			Gap(6).
			ClipX()
		btn.Children(func() {
			ui.Text(c, label).FontSize(12).TextColor(theme.ColorAccent).SingleLine().Grow(1).Basis(0)
			mediaview.DrawIcon(c, "external-link", 12, theme.ColorAccent, 1.8)
		})
		if btn.Clicked() {
			_ = h.OpenExternal(musicURL)
		}
		return
	}
	ui.Row(c).FillWidth().Padding(6, 10).Radius(8).Background(theme.ColorBgSecondary).Children(func() {
		ui.Text(c, label).FontSize(12).TextColor(theme.ColorTextMuted).SingleLine()
	})
}

func formatMobileReplyHint(target *companionapi.ItemReplyTargetDTO, threadIDs []string) string {
	if target == nil {
		return ""
	}
	sid := strings.TrimSpace(target.StatusID)
	if sid != "" {
		for _, id := range threadIDs {
			if id == sid {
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

func sameOriginDTO(a, b *companionapi.ItemOriginDTO) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.TrimSpace(a.ID) != "" && strings.TrimSpace(a.ID) == strings.TrimSpace(b.ID)
}

func (p *Page) renderOriginBox(c *ui.Context, h pagekit.Host, itemKey, fallbackSite string, orig *companionapi.ItemOriginDTO, media, nestedMedia mobileOriginMedia) {
	p.renderOriginBoxDepth(c, h, itemKey, fallbackSite, orig, media, nestedMedia, 0)
}

func (p *Page) renderOriginBoxDepth(c *ui.Context, h pagekit.Host, itemKey, fallbackSite string, orig *companionapi.ItemOriginDTO, media, nestedMedia mobileOriginMedia, depth int) {
	if orig == nil {
		return
	}
	bg := theme.ColorBgMain
	padV, padH := float32(10), float32(12)
	radius := float32(10)
	boxLabel := "原内容卡片 " + firstNonEmpty(orig.ID, orig.AuthorName, "origin")
	if depth > 0 {
		bg = theme.ColorBgPanel
		padV, padH = 8, 10
		radius = 8
		boxLabel = "内层引用卡片 " + firstNonEmpty(orig.ID, orig.AuthorName, "nested")
	}
	ui.Column(c).
		Label(boxLabel).
		FillWidth().
		Padding(padV, padH).
		Radius(radius).
		Background(bg).
		Border(1, theme.ColorBorder).
		Gap(6).
		ClipX().
		Children(func() {
			if orig.Unavailable {
				reason := firstNonEmpty(orig.UnavailableReason, "原内容已删除或不可见")
				ui.Text(c, reason).FontSize(13).TextColor(theme.ColorTextMuted)
				return
			}
			origSite := firstNonEmpty(orig.Site, fallbackSite)
			origIsX := strings.EqualFold(strings.TrimSpace(origSite), "x")
			origAuthorName := strings.TrimSpace(orig.AuthorName)
			origHandle := strings.TrimPrefix(strings.TrimSpace(orig.AuthorUniqueID), "@")
			origPostURL, hasOrigPostURL := mobileOriginPostURL(origSite, orig.CanonicalURL, orig.ID, origHandle)
			if origAuthorName != "" || origHandle != "" || hasOrigPostURL {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).ClipX().Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(4).Grow(1).Basis(0).ClipX().Children(func() {
						if origAuthorName != "" {
							ui.Text(c, origAuthorName).FontSize(12).FontWeight(600).TextColor(theme.ColorTextMuted).SingleLine().Shrink(1)
						}
						if origHandle != "" {
							if origIsX {
								p.renderMobileXHandleLink(c, h, origHandle, 12, "打开X原帖主页 @"+origHandle)
							} else {
								ui.Text(c, "@"+origHandle).FontSize(12).FontWeight(600).TextColor(theme.ColorTextMuted).SingleLine().Shrink(1)
							}
						}
						if orig.Site != "" && depth == 0 {
							ui.Text(c, "· "+mediaview.SiteLabel(orig.Site)).FontSize(12).TextColor(theme.ColorTextMuted).SingleLine().Shrink(0)
						}
					})
					if hasOrigPostURL {
						origBtn := ui.Button(c, "").
							Label("打开原内容 "+firstNonEmpty(orig.ID, origHandle, "origin")).
							Background(ui.Color{}).
							Padding(2, 4).
							Shrink(0)
						origBtn.Children(func() {
							ui.Text(c, "原内容").FontSize(12).FontWeight(500).TextColor(theme.ColorAccent).SingleLine()
						})
						if origBtn.Clicked() {
							_ = h.OpenExternal(origPostURL)
						}
					}
				})
			}
			p.renderMobileReplyHint(c, h, orig.InReplyTo, nil, 11)
			if orig.Title != "" && orig.Title != orig.Text {
				ui.Text(c, orig.Title).FontSize(13).FontWeight(600).TextColor(theme.ColorTextMain).MaxLines(2)
			}
			if orig.Text != "" {
				maxLines := 6
				if depth > 0 {
					maxLines = 4
				}
				ui.Text(c, orig.Text).FontSize(13).LineHeight(theme.LineHeightBody).TextColor(theme.ColorTextMain).MaxLines(maxLines)
			}
			if links := mediaview.ExtractLinksForSite(origSite, orig.Text, orig.Links); len(links) > 0 {
				p.renderExternalLinks(c, h, links)
			}
			if len(media.Images) > 0 {
				p.renderPostImages(c, h, media.Images)
			}
			for vi, vid := range media.Videos {
				p.renderCompactThreadVideoCardSized(c, h, itemKey, vid, vi, depth > 0)
			}
			if orig.Card != nil {
				p.renderRichCard(c, h, orig.Card)
			}
			// Strictly cap nested origin recursion at 1 level (DEC-091).
			if depth == 0 && orig.Origin != nil {
				p.renderOriginBoxDepth(c, h, itemKey, origSite, orig.Origin, nestedMedia, mobileOriginMedia{}, depth+1)
			}
		})
}

func (p *Page) renderRichCard(c *ui.Context, h pagekit.Host, card *companionapi.ItemRichCardDTO) {
	ui.Column(c).
		FillWidth().
		Padding(10, 12).
		Radius(10).
		Background(theme.ColorBgPanel).
		Border(1, theme.ColorBorder).
		Gap(4).
		Children(func() {
			if card.Label != "" {
				ui.Text(c, card.Label).FontSize(11).FontWeight(600).TextColor(theme.ColorTextMuted).SingleLine()
			}
			if card.Title != "" {
				ui.Text(c, card.Title).FontSize(13).FontWeight(600).TextColor(theme.ColorTextMain).MaxLines(2)
			}
			if card.Desc != "" {
				ui.Text(c, card.Desc).FontSize(12).LineHeight(theme.LineHeightCompact).TextColor(theme.ColorTextMuted).MaxLines(2)
			}
			if mediaview.IsSafeExternalURL(card.URL) {
				u := card.URL
				btn := ui.Button(c, "").
					Label("打开外链 "+firstNonEmpty(card.Title, card.Label)).
					Background(ui.Color{}).Padding(2, 0).AlignSelf(ui.Start)
				btn.Children(func() {
					ui.Text(c, "在浏览器中打开").FontSize(12).FontWeight(500).TextColor(theme.ColorAccent)
				})
				if btn.Clicked() {
					_ = h.OpenExternal(u)
				}
			}
		})
}

func (p *Page) triggerOpenImages(h pagekit.Host, items []mediaview.ImageItem, idx int) {
	if p.openImageFn != nil {
		p.openImageFn(h, items, idx)
		return
	}
	mediaview.OpenImageViewer(h, items, idx)
}

func (p *Page) triggerOpenVideo(h pagekit.Host, req mediaview.VideoRequest) {
	if p.openVideoFn != nil {
		p.openVideoFn(h, req)
		return
	}
	mediaview.OpenVideoPlayer(h, req)
}

func postTypeLabel(item companionapi.FeedItem) string {
	if item.TypeLabel != "" {
		return item.TypeLabel
	}
	if item.IsForward {
		return "转发"
	}
	switch item.Kind {
	case "live":
		return "直播录像"
	case "video":
		return "视频"
	case "dynamic":
		return "动态"
	default:
		return ""
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
