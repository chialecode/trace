package subscriptions

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/mediaview"
	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/videoplayer"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/mobile"
)

type viewableImage struct {
	Path        string
	NoWatermark string
	Motion      string
	GIF         bool
}

type playableSegment struct {
	Label          string
	RelPath        string
	CoverRelPath   string
	Codec          string
	AudioCodec     string
	Width          int
	Height         int
	QualityName    string
	DurationSec    int
	DanmakuRelPath string
	Subtitles      []mediaview.SubtitleSource
	Chapters       []mediaview.VideoChapter
}

type subOriginMedia struct {
	Images []viewableImage
	Videos []playableSegment
}

func subOriginAvailability(item companionapi.FeedItem) (hasOrigin, hasNested bool) {
	hasOrigin = item.Origin != nil && !item.Origin.Unavailable
	hasNested = hasOrigin && item.Origin.Origin != nil && !item.Origin.Origin.Unavailable
	return hasOrigin, hasNested
}

func defaultSubVideoLabel(siteID string) string {
	if strings.EqualFold(strings.TrimSpace(siteID), "x") {
		return "X 视频"
	}
	return "视频"
}

func splitSubFeedMediaByOrigin(item companionapi.FeedItem) (outer, orig, nested subOriginMedia) {
	hasOrigin, hasNested := subOriginAvailability(item)
	routeBucket := func(fromOrigin, fromNested bool) *subOriginMedia {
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
	seenImg := make(map[string]bool)
	appendImg := func(dst *subOriginMedia, im viewableImage) {
		if im.Path == "" || seenImg[im.Path] {
			return
		}
		seenImg[im.Path] = true
		dst.Images = append(dst.Images, im)
	}
	notePageVideos := make(map[string]bool)

	for _, pg := range item.NotePages {
		if pg.Video != "" {
			notePageVideos[pg.Video] = true
		}
		dst := routeBucket(pg.FromOrigin, pg.FromNestedOrigin)
		isGIF := pg.GIF || strings.EqualFold(pg.Kind, "gif")
		if pg.Video != "" && !isGIF {
			codec := ""
			qName := item.QualitySummary
			w, h := pg.Width, pg.Height
			if pg.VideoInfo != nil {
				codec = pg.VideoInfo.Codec
				qName = firstNonEmpty(pg.VideoInfo.QualityName, item.QualitySummary)
				if w == 0 {
					w = pg.VideoInfo.Width
				}
				if h == 0 {
					h = pg.VideoInfo.Height
				}
			}
			dst.Videos = append(dst.Videos, playableSegment{
				Label:        defaultSubVideoLabel(item.Site),
				RelPath:      pg.Video,
				CoverRelPath: firstNonEmpty(pg.Cover, pg.Image),
				Codec:        codec,
				Width:        w,
				Height:       h,
				QualityName:  qName,
				DurationSec:  pg.Duration,
			})
			continue
		}
		if path := firstNonEmpty(pg.Image, pg.Cover); path != "" {
			motion := pg.Motion
			if motion == "" && isGIF && pg.Video != "" {
				motion = pg.Video
			}
			appendImg(dst, viewableImage{
				Path:        path,
				NoWatermark: pg.NoWatermark,
				Motion:      motion,
				GIF:         isGIF,
			})
		}
	}

	for _, im := range item.Images {
		p := strings.TrimSpace(im.Path)
		if p == "" {
			continue
		}
		dst := routeBucket(im.FromOrigin, im.FromNestedOrigin)
		appendImg(dst, viewableImage{
			Path:        p,
			NoWatermark: im.NoWatermark,
			Motion:      im.Motion,
			GIF:         im.GIF,
		})
	}

	if (item.Live != nil && len(item.Live.Segments) > 0) || len(item.Parts) > 0 {
		outer.Videos = append(outer.Videos, collectPlayableVideos(item)...)
		return outer, orig, nested
	}

	if strings.TrimSpace(item.VideoRelPath) != "" && !notePageVideos[item.VideoRelPath] {
		nestedOwns := item.Origin != nil && item.Origin.VideoFromNestedOrigin
		origOwns := item.Origin != nil && item.Origin.VideoFromOrigin
		switch {
		case nestedOwns && hasNested:
			nested.Videos = append(nested.Videos, playableSegment{
				Label:        firstNonEmpty(item.Origin.Origin.Title, defaultSubVideoLabel(item.Site)),
				RelPath:      item.VideoRelPath,
				CoverRelPath: item.CoverRelPath,
				QualityName:  item.QualitySummary,
				DurationSec:  item.Duration,
			})
		case (nestedOwns || origOwns) && hasOrigin:
			orig.Videos = append(orig.Videos, playableSegment{
				Label:        firstNonEmpty(item.Origin.Title, defaultSubVideoLabel(item.Site)),
				RelPath:      item.VideoRelPath,
				CoverRelPath: item.CoverRelPath,
				QualityName:  item.QualitySummary,
				DurationSec:  item.Duration,
			})
		default:
			outer.Videos = append(outer.Videos, playableSegment{
				Label:        firstNonEmpty(item.Title, defaultSubVideoLabel(item.Site)),
				RelPath:      item.VideoRelPath,
				CoverRelPath: item.CoverRelPath,
				QualityName:  item.QualitySummary,
				DurationSec:  item.Duration,
			})
		}
	}

	return outer, orig, nested
}

func collectPlayableVideos(item companionapi.FeedItem) []playableSegment {
	var out []playableSegment
	if item.Live != nil && len(item.Live.Segments) > 0 {
		for i, seg := range item.Live.Segments {
			if strings.TrimSpace(seg.File) == "" {
				continue
			}
			out = append(out, playableSegment{
				Label:       fmt.Sprintf("第 %d 段", i+1),
				RelPath:     seg.File,
				Codec:       firstNonEmpty(seg.Codec, item.Live.Codec),
				QualityName: firstNonEmpty(seg.QualityName, item.Live.QualityName),
				DurationSec: int(seg.DurationSec),
			})
		}
		return out
	}
	if len(item.Parts) > 0 {
		for i, pt := range item.Parts {
			if strings.TrimSpace(pt.File) == "" {
				continue
			}
			lbl := pt.Title
			if lbl == "" {
				pNum := pt.Page
				if pNum <= 0 {
					pNum = i + 1
				}
				lbl = fmt.Sprintf("P%d", pNum)
			}
			out = append(out, playableSegment{
				Label:          lbl,
				RelPath:        pt.File,
				Codec:          pt.Codecs,
				AudioCodec:     pt.AudioName,
				Width:          pt.Width,
				Height:         pt.Height,
				QualityName:    pt.QualityName,
				DurationSec:    pt.Duration,
				DanmakuRelPath: pt.DanmakuRelPath,
				Subtitles:      mediaview.SubtitlesFromDTO(pt.Subtitles),
				Chapters:       mediaview.ChaptersFromDTO(pt.Chapters),
			})
		}
		return out
	}
	if strings.TrimSpace(item.VideoRelPath) != "" {
		out = append(out, playableSegment{
			Label:       firstNonEmpty(item.Title, "视频"),
			RelPath:     item.VideoRelPath,
			QualityName: item.QualitySummary,
			DurationSec: item.Duration,
		})
	}
	return out
}

// openImageViewer pushes a full-screen zoomable image viewer window (FR-MOB-013 / FR-MOB-015).
func (p *Page) openImageViewer(h pagekit.Host, item companionapi.FeedItem, imgs []viewableImage, startIdx int) {
	if len(imgs) == 0 {
		return
	}
	mediaview.CloseAllActive()
	if startIdx < 0 || startIdx >= len(imgs) {
		startIdx = 0
	}
	pageSt := mobile.PageState{Page: startIdx}
	zoomStates := make([]mobile.ZoomState, len(imgs))
	showOriginal := false
	useNoWatermark := false

	var (
		mu      sync.Mutex
		win     *mygo.Window
		childID uint64
		closed  bool
	)
	cleanup := func(fromOnClose bool) {
		mu.Lock()
		if closed {
			mu.Unlock()
			return
		}
		closed = true
		id := childID
		childID = 0
		w := win
		mu.Unlock()

		p.unregisterChildWindow(id)
		if !fromOnClose && w != nil {
			w.Close()
		}
	}
	childID = p.registerChildWindow(func() { cleanup(false) })

	title := firstNonEmpty(item.Title, "查看图片")
	w := h.PushWindow(title, func(c *ui.Context) {
		mu.Lock()
		isClosed := closed
		mu.Unlock()
		if isClosed {
			return
		}
		c.SetTheme(theme.TraceTheme())
		c.OnWindowShortcut(0, ui.KeyEscape, func() { cleanup(false) })
		c.OnWindowShortcut(0, ui.KeyBack, func() { cleanup(false) })
		curIdx := pageSt.Page
		if curIdx < 0 || curIdx >= len(imgs) {
			curIdx = 0
		}
		cur := imgs[curIdx]

		ui.Box(c).Fill().Background(ui.Hex("#08080a")).Children(func() {
			// Zoomable swipeable pager fills full viewport behind floating glass controls.
			mobile.PageView(c, &pageSt, len(imgs), func(i int) {
				im := imgs[i]
				rel := im.Path
				if useNoWatermark && im.NoWatermark != "" {
					rel = im.NoWatermark
				}
				reqPath := companionapi.MediaPath(item.ItemKey, rel)
				maxSide := 2560
				if i != curIdx {
					cols := mediaview.GridColumns(len(imgs))
					reqPath = mediaview.MediaGridPath(item.ItemKey, rel, cols)
					maxSide = mediaview.GridEdge(cols)
				} else if !showOriginal && !im.GIF {
					reqPath += "?w=2560"
				} else {
					maxSide = 0
				}
				bmp := p.lookupBitmap(h, reqPath, maxSide)
				mobile.Zoomable(c.Key(i), &zoomStates[i], mobile.ZoomOptions{
					Min:       1,
					Max:       4,
					DoubleTap: 2,
				}, func() {
					ui.Box(c).Fill().Center().Children(func() {
						if bmp != nil {
							ui.Image(c, bmp).Fill().Fit(ui.Contain)
						} else {
							ui.Text(c, "正在加载图片…").FontSize(14).TextColor(theme.ColorWhite)
						}
					})
				}).Fill()
			}).Fill()

			// Floating dark Liquid Glass top bar.
			ui.Row(c).
				Absolute().Top(12).Left(12).Right(12).ZIndex(10).
				AlignItems(ui.Center).
				Justify(ui.SpaceBetween).
				Gap(8).
				ClipX().
				Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
						closeBtn := theme.DarkGlassCircleButton(c, "关闭看图", 42)
						closeBtn.Children(func() {
							mediaview.DrawIcon(c, "close", 18, theme.ColorWhite, 2.0)
						})
						if closeBtn.Clicked() {
							cleanup(false)
						}

						theme.DarkGlassBar(c, 999).Padding(7, 13).Children(func() {
							ui.Text(c, fmt.Sprintf("%d / %d", curIdx+1, len(imgs))).
								FontSize(13).FontWeight(600).TextColor(theme.ColorWhite).SingleLine()
						})
					})

					ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
						if cur.NoWatermark != "" {
							wmLbl := "无水印"
							wmTint := ui.RGBA(255, 255, 255, 0.16)
							if useNoWatermark {
								wmLbl = "官方原图"
								wmTint = theme.ColorAccent.Alpha(0.84)
							}
							wmBtn := theme.DarkGlassPillButton(c, "切换原图或无水印", 38, wmTint)
							wmBtn.Children(func() {
								ui.Text(c, wmLbl).FontSize(12).FontWeight(600).TextColor(theme.ColorWhite).SingleLine()
							})
							if wmBtn.Clicked() {
								useNoWatermark = !useNoWatermark
							}
						}
						origLbl := "查看原图"
						origTint := ui.RGBA(255, 255, 255, 0.16)
						if showOriginal {
							origLbl = "已加载原图"
							origTint = theme.ColorAccent.Alpha(0.84)
						}
						origBtn := theme.DarkGlassPillButton(c, "查看原图", 38, origTint)
						origBtn.Children(func() {
							ui.Text(c, origLbl).FontSize(12).FontWeight(600).TextColor(theme.ColorWhite).SingleLine()
						})
						if origBtn.Clicked() {
							showOriginal = true
						}
					})
				})
		})
	})
	mu.Lock()
	win = w
	wasClosed := closed
	mu.Unlock()
	if w != nil {
		if wasClosed {
			w.Close()
		} else {
			w.OnClose(func(*mygo.CloseEvent) { cleanup(true) })
			w.OnClosed(func() { cleanup(true) })
			if w.IsDestroyed() {
				cleanup(true)
			}
		}
	}
}

// openVideoPlayer delegates to the shared mediaview.VideoPlayer so subscription
// videos get two-layer codec checking, landscape fullscreen, danmaku, subtitles,
// and chapter jumps (FR-MOB-014, FR-MOB-015, FR-MOB-030).
func (p *Page) openVideoPlayer(h pagekit.Host, item companionapi.FeedItem, segs []playableSegment) {
	if len(segs) == 0 || h == nil {
		return
	}
	tracks := make([]mediaview.VideoTrack, 0, len(segs))
	for _, seg := range segs {
		tracks = append(tracks, mediaview.VideoTrack{
			Label:          seg.Label,
			RelPath:        seg.RelPath,
			DurationSec:    seg.DurationSec,
			CodecHint:      firstNonEmpty(seg.Codec, item.QualitySummary),
			AudioCodecHint: seg.AudioCodec,
			Width:          seg.Width,
			Height:         seg.Height,
			QualitySummary: firstNonEmpty(seg.QualityName, item.QualitySummary),
			DanmakuRelPath: seg.DanmakuRelPath,
			Subtitles:      seg.Subtitles,
			Chapters:       seg.Chapters,
		})
	}
	mediaview.OpenVideoPlayer(h, mediaview.VideoRequest{
		ItemKey:         item.ItemKey,
		Title:           firstNonEmpty(item.Title, "视频播放"),
		IsLiveRecording: item.Kind == "live" || (item.Live != nil && len(item.Live.Segments) > 0),
		Tracks:          tracks,
	})
}

// classifyVideoPlaybackError distinguishes codec incompatibility from network/stream playback errors.
// Returns (unsupportedCodecMsg, playbackErrMsg).
func classifyVideoPlaybackError(codec string, st videoplayer.State) (string, string) {
	if st.Error != "" {
		if isLikelyCodecError(st.Error) {
			return formatUnsupportedCodecMessage(codec, st.Error), ""
		}
		return "", "视频播放出错：" + strings.TrimSpace(st.Error)
	}
	if st.Ready && st.Width == 0 && st.Height == 0 {
		// Android MediaPlayer silently drops unsupported video tracks while playing audio (design §6 / §9.3).
		return formatUnsupportedCodecMessage(codec, ""), ""
	}
	return "", ""
}

func isLikelyCodecError(rawErr string) bool {
	lower := strings.ToLower(strings.TrimSpace(rawErr))
	for _, kw := range []string{"network", "timeout", "timed out", "connection", "refused", "reset", "eof", "http ", "502", "503", "403", "unreachable", "io_error"} {
		if strings.Contains(lower, kw) {
			return false
		}
	}
	for _, kw := range []string{"unsupported", "codec", "decode", "decoder", "format", "mediacodec", "-1010", "-2147483648", "av1", "hevc", "flac"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func formatUnsupportedCodecMessage(codec, rawErr string) string {
	upper := strings.ToUpper(strings.TrimSpace(codec))
	switch {
	case strings.Contains(upper, "AV1") || strings.Contains(upper, "AV01"):
		return "这台手机不能播放 AV1 视频"
	case strings.Contains(upper, "HEVC") || strings.Contains(upper, "H265") || strings.Contains(upper, "H.265"):
		return "这台手机不能播放 HEVC 视频"
	case strings.Contains(upper, "FLAC"):
		return "这台手机不能播放 FLAC 音轨"
	case upper != "":
		return fmt.Sprintf("这台手机不能播放 %s 视频", upper)
	case rawErr != "":
		return "这台手机无法解码此视频（" + rawErr + "）"
	default:
		return "这台手机不能播放此视频编码"
	}
}

func formatTimeDur(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return formatDurationSec(int(d.Seconds()))
}
