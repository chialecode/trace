package home

import (
	"fmt"
	"strings"

	"trace.invalid/trace/cmd/trace-mobile/internal/mediaview"
	"trace.invalid/trace/internal/companionapi"
)

type mobileOriginMedia struct {
	Images []mediaview.ImageItem
	Videos []mobileThreadVideo
}

func feedOriginAvailability(item companionapi.FeedItem) (hasOrigin, hasNested bool) {
	hasOrigin = item.Origin != nil && !item.Origin.Unavailable
	hasNested = hasOrigin && item.Origin.Origin != nil && !item.Origin.Origin.Unavailable
	return hasOrigin, hasNested
}

func defaultMobileVideoTitle(siteID string) string {
	if strings.EqualFold(strings.TrimSpace(siteID), "x") {
		return "X 视频"
	}
	return "视频"
}

func notePageToMobileVideo(item companionapi.FeedItem, reqTitle string, np companionapi.NotePageDTO) mobileThreadVideo {
	spec := ""
	codec := ""
	w, h := np.Width, np.Height
	if np.VideoInfo != nil {
		codec = np.VideoInfo.Codec
		spec = strings.TrimSpace(strings.Join(nonEmptyStrings(np.VideoInfo.QualityName, np.VideoInfo.Codec), " · "))
		if w == 0 {
			w = np.VideoInfo.Width
		}
		if h == 0 {
			h = np.VideoInfo.Height
		}
	}
	cardTitle := defaultMobileVideoTitle(item.Site)
	playTitle := firstNonEmpty(reqTitle, item.Title, cardTitle)
	return mobileThreadVideo{
		Title:        cardTitle,
		CoverRelPath: firstNonEmpty(np.Cover, np.Image),
		DurationSec:  np.Duration,
		QualitySpec:  firstNonEmpty(spec, item.QualitySummary),
		Req: mediaview.VideoRequest{
			ItemKey: item.ItemKey,
			Title:   playTitle,
			Tracks: []mediaview.VideoTrack{{
				Label:          cardTitle,
				RelPath:        np.Video,
				DurationSec:    np.Duration,
				CodecHint:      firstNonEmpty(codec, item.QualitySummary),
				Width:          w,
				Height:         h,
				QualitySummary: firstNonEmpty(spec, item.QualitySummary),
			}},
		},
	}
}

func standaloneFeedVideoEntry(item companionapi.FeedItem, cardTitle, reqTitle string) mobileThreadVideo {
	cardTitle = firstNonEmpty(cardTitle, defaultMobileVideoTitle(item.Site))
	playTitle := firstNonEmpty(reqTitle, cardTitle, item.Title, "视频")
	return mobileThreadVideo{
		Title:        cardTitle,
		CoverRelPath: item.CoverRelPath,
		DurationSec:  item.Duration,
		QualitySpec:  item.QualitySummary,
		Req: mediaview.VideoRequest{
			ItemKey: item.ItemKey,
			Title:   playTitle,
			Tracks: []mediaview.VideoTrack{{
				Label:          cardTitle,
				RelPath:        item.VideoRelPath,
				DurationSec:    item.Duration,
				CodecHint:      item.QualitySummary,
				QualitySummary: item.QualitySummary,
			}},
		},
	}
}

func splitFeedMediaByOrigin(item companionapi.FeedItem) (outer, orig, nested mobileOriginMedia, outerVideoReq mediaview.VideoRequest, hasOuterVideo bool) {
	hasOrigin, hasNested := feedOriginAvailability(item)
	routeBucket := func(fromOrigin, fromNested bool) *mobileOriginMedia {
		if fromNested {
			if hasNested {
				return &nested
			}
			if hasOrigin {
				return &orig
			}
			return &outer
		}
		if fromOrigin && hasOrigin {
			return &orig
		}
		return &outer
	}
	layerTitle := func(dst *mobileOriginMedia) string {
		switch dst {
		case &nested:
			if item.Origin != nil && item.Origin.Origin != nil {
				return firstNonEmpty(item.Origin.Origin.Title, item.Origin.Origin.Text)
			}
		case &orig:
			if item.Origin != nil {
				return firstNonEmpty(item.Origin.Title, item.Origin.Text)
			}
		}
		return firstNonEmpty(item.Title, item.Text)
	}

	seenImg := make(map[string]bool)
	appendImg := func(dst *mobileOriginMedia, im mediaview.ImageItem) {
		if im.RelPath == "" || seenImg[im.RelPath] {
			return
		}
		seenImg[im.RelPath] = true
		dst.Images = append(dst.Images, im)
	}
	notePageVideos := make(map[string]bool)

	for _, np := range item.NotePages {
		if np.Video != "" {
			notePageVideos[np.Video] = true
		}
		dst := routeBucket(np.FromOrigin, np.FromNestedOrigin)
		isGIF := np.GIF || strings.EqualFold(np.Kind, "gif")
		if np.Video != "" && !isGIF {
			dst.Videos = append(dst.Videos, notePageToMobileVideo(item, layerTitle(dst), np))
			continue
		}
		if rel := firstNonEmpty(np.Image, np.Cover); rel != "" {
			motion := np.Motion
			if motion == "" && isGIF && np.Video != "" {
				motion = np.Video
			}
			appendImg(dst, mediaview.ImageItem{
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

	for _, im := range item.Images {
		if im.Path == "" {
			continue
		}
		dst := routeBucket(im.FromOrigin, im.FromNestedOrigin)
		appendImg(dst, mediaview.ImageItem{
			ItemKey:            item.ItemKey,
			RelPath:            im.Path,
			NoWatermarkRelPath: im.NoWatermark,
			MotionRelPath:      im.Motion,
			GIF:                im.GIF,
			Width:              im.Width,
			Height:             im.Height,
		})
	}

	if (item.Live != nil && len(item.Live.Segments) > 0) || len(item.Parts) > 0 {
		outerVideoReq, hasOuterVideo = buildFeedVideoRequest(item)
		return outer, orig, nested, outerVideoReq, hasOuterVideo
	}

	if item.VideoRelPath != "" && !notePageVideos[item.VideoRelPath] {
		nestedOwns := item.Origin != nil && item.Origin.VideoFromNestedOrigin
		origOwns := item.Origin != nil && item.Origin.VideoFromOrigin
		switch {
		case nestedOwns && hasNested:
			title := firstNonEmpty(item.Origin.Origin.Title, defaultMobileVideoTitle(item.Site))
			nested.Videos = append(nested.Videos, standaloneFeedVideoEntry(item, title, firstNonEmpty(item.Origin.Origin.Title, item.Origin.Origin.Text)))
		case (nestedOwns || origOwns) && hasOrigin:
			title := firstNonEmpty(item.Origin.Title, defaultMobileVideoTitle(item.Site))
			orig.Videos = append(orig.Videos, standaloneFeedVideoEntry(item, title, firstNonEmpty(item.Origin.Title, item.Origin.Text)))
		default:
			outerVideoReq, hasOuterVideo = buildFeedVideoRequest(item)
		}
	}

	return outer, orig, nested, outerVideoReq, hasOuterVideo
}

func buildFeedVideoRequest(item companionapi.FeedItem) (mediaview.VideoRequest, bool) {
	title := firstNonEmpty(item.Title, item.Text, "视频")

	// 1. Live recording with multi-segment sequential playback.
	if item.Live != nil && len(item.Live.Segments) > 0 {
		tracks := make([]mediaview.VideoTrack, 0, len(item.Live.Segments))
		for i, seg := range item.Live.Segments {
			if seg.File == "" {
				continue
			}
			spec := strings.TrimSpace(strings.Join(nonEmptyStrings(seg.QualityName, seg.Codec), " · "))
			if spec == "" {
				spec = item.QualitySummary
			}
			tracks = append(tracks, mediaview.VideoTrack{
				Label:          fmt.Sprintf("第 %d 段", i+1),
				RelPath:        seg.File,
				DurationSec:    int(seg.DurationSec),
				CodecHint:      firstNonEmpty(seg.Codec, item.Live.Codec, item.QualitySummary),
				Width:          seg.Width,
				Height:         seg.Height,
				QualitySummary: spec,
			})
		}
		if len(tracks) > 0 {
			return mediaview.VideoRequest{
				ItemKey:         item.ItemKey,
				Title:           firstNonEmpty(item.Title, "直播录像"),
				IsLiveRecording: true,
				Tracks:          tracks,
			}, true
		}
	}

	// 2. Multi-P video parts.
	if len(item.Parts) > 0 {
		tracks := make([]mediaview.VideoTrack, 0, len(item.Parts))
		for _, part := range item.Parts {
			if part.File == "" {
				continue
			}
			spec := strings.TrimSpace(strings.Join(nonEmptyStrings(part.QualityName, part.Codecs, part.AudioName), " · "))
			tracks = append(tracks, mediaview.VideoTrack{
				Label:          firstNonEmpty(part.Title, fmt.Sprintf("P%d", part.Page)),
				RelPath:        part.File,
				DurationSec:    part.Duration,
				CodecHint:      firstNonEmpty(part.Codecs, item.QualitySummary),
				AudioCodecHint: part.AudioName,
				Width:          part.Width,
				Height:         part.Height,
				QualitySummary: firstNonEmpty(spec, item.QualitySummary),
				DanmakuRelPath: part.DanmakuRelPath,
				Subtitles:      mediaview.SubtitlesFromDTO(part.Subtitles),
				Chapters:       mediaview.ChaptersFromDTO(part.Chapters),
			})
		}
		if len(tracks) > 0 {
			return mediaview.VideoRequest{
				ItemKey: item.ItemKey,
				Title:   title,
				Tracks:  tracks,
			}, true
		}
	}

	// 3. Single video file or note video pages.
	if item.VideoRelPath != "" {
		return mediaview.VideoRequest{
			ItemKey: item.ItemKey,
			Title:   title,
			Tracks: []mediaview.VideoTrack{{
				Label:          title,
				RelPath:        item.VideoRelPath,
				DurationSec:    item.Duration,
				CodecHint:      item.QualitySummary,
				QualitySummary: item.QualitySummary,
			}},
		}, true
	}

	// 4. NotePages video entries.
	tracks := make([]mediaview.VideoTrack, 0)
	for i, np := range item.NotePages {
		if np.Video == "" {
			continue
		}
		codecHint := ""
		spec := ""
		w, h := np.Width, np.Height
		if np.VideoInfo != nil {
			codecHint = np.VideoInfo.Codec
			spec = strings.TrimSpace(strings.Join(nonEmptyStrings(np.VideoInfo.QualityName, np.VideoInfo.Codec), " · "))
			if w == 0 {
				w = np.VideoInfo.Width
			}
			if h == 0 {
				h = np.VideoInfo.Height
			}
		}
		tracks = append(tracks, mediaview.VideoTrack{
			Label:          fmt.Sprintf("视频 %d", i+1),
			RelPath:        np.Video,
			DurationSec:    np.Duration,
			CodecHint:      firstNonEmpty(codecHint, item.QualitySummary),
			Width:          w,
			Height:         h,
			QualitySummary: firstNonEmpty(spec, item.QualitySummary),
		})
	}
	if len(tracks) > 0 {
		return mediaview.VideoRequest{
			ItemKey: item.ItemKey,
			Title:   title,
			Tracks:  tracks,
		}, true
	}

	return mediaview.VideoRequest{}, false
}

func nonEmptyStrings(vals ...string) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}
