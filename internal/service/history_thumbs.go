package service

import (
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"net/url"
	"strings"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

const (
	maxHistoryThumbSourcePix = 100_000_000 // 100 MP source decode ceiling (covers Weibo long images before downscaling to <=640px PNG)
)

func formatHistoryDuration(seconds int) string {
	if seconds <= 0 {
		return ""
	}
	h := seconds / 3600
	m := (seconds % 3600) / 60
	s := seconds % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

// FetchHistoryThumbs downloads and stores the thumbnails of a recent-parse
// entry after OpenLink returned. Image failures leave the placeholder; an
// entry removed meanwhile gets nothing.
func (b *Backend) FetchHistoryThumbs(ctx context.Context, job HistoryThumbJob) error {
	jobSite, err := normalizeSiteID(job.Site)
	if err != nil {
		return err
	}
	if err := b.requireSiteLogin(jobSite); err != nil {
		return err
	}
	if b.history == nil {
		return nil
	}
	var thumbs []storage.HistoryThumbnail
	for _, want := range []struct{ role, url string }{{"avatar", job.AvatarURL}, {"cover", job.CoverURL}} {
		if t := b.fetchHistoryThumbForSite(ctx, jobSite, want.role, want.url); len(t.Data) > 0 {
			thumbs = append(thumbs, t)
		}
	}
	if job.Kind == "user" && b.subs != nil {
		if _, ok := b.subs.OwnerOf(string(jobSite), job.ID); ok {
			b.rememberAccountAvatar(string(jobSite), job.ID, job.AvatarURL)
		}
	}
	if len(thumbs) == 0 {
		return nil
	}
	return b.history.AttachThumbs(string(jobSite), job.Kind, job.ID, thumbs...)
}

func (b *Backend) fetchHistoryThumb(ctx context.Context, role, rawURL string) storage.HistoryThumbnail {
	return b.fetchHistoryThumbForSite(ctx, site.Bilibili, role, rawURL)
}

func (b *Backend) fetchHistoryThumbForSite(ctx context.Context, siteID site.ID, role, rawURL string) storage.HistoryThumbnail {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || b.history == nil || b.requireSiteLogin(siteID) != nil {
		return storage.HistoryThumbnail{}
	}
	if strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "http://127.0.0.1") && !strings.HasPrefix(rawURL, "http://localhost") {
		rawURL = "https://" + strings.TrimPrefix(rawURL, "http://")
	}
	sourceLimit := int64(storage.MaxHistoryThumbBytes)
	if role == "cover" {
		sourceLimit = site.DefaultMaxImageBytes
	}
	var raw []byte
	var err error
	switch siteID {
	case site.Douyin:
		if b.douyin == nil {
			return storage.HistoryThumbnail{}
		}
		raw, _, err = b.douyin.FetchImageLimited(ctx, rawURL, sourceLimit)
	case site.Weibo:
		if b.weibo == nil {
			return storage.HistoryThumbnail{}
		}
		raw, _, err = b.weibo.FetchImageLimited(ctx, rawURL, sourceLimit)
	case site.X:
		if b.x == nil {
			return storage.HistoryThumbnail{}
		}
		raw, _, err = b.x.FetchImageLimited(ctx, rawURL, sourceLimit)
	case site.Bilibili:
		if b.bili == nil {
			return storage.HistoryThumbnail{}
		}
		raw, err = b.bili.FetchImageLimited(ctx, rawURL, sourceLimit)
	default:
		return storage.HistoryThumbnail{}
	}
	if err != nil || len(raw) == 0 || int64(len(raw)) > sourceLimit {
		return storage.HistoryThumbnail{}
	}
	if site.LooksLikeDisguisedImageText(raw) || site.LooksLikeExpiredPlaceholderImageBytesForSite(siteID, raw, rawURL, 0, 0, false) {
		return storage.HistoryThumbnail{}
	}
	if _, ok := site.SniffImageMagicBytes(raw); !ok {
		return storage.HistoryThumbnail{}
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxHistoryThumbSourcePix {
		return storage.HistoryThumbnail{}
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return storage.HistoryThumbnail{}
	}
	w, h := cfg.Width, cfg.Height
	maxSide := 640
	if role == "avatar" {
		maxSide = 128
	}
	if w > maxSide {
		h, w = max(1, int(int64(h)*int64(maxSide)/int64(w))), maxSide
	}
	if h > maxSide {
		w, h = max(1, int(int64(w)*int64(maxSide)/int64(h))), maxSide
	}
	small := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.ApproxBiLinear.Scale(small, small.Bounds(), img, img.Bounds(), draw.Src, nil)
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, small); err != nil {
		return storage.HistoryThumbnail{}
	}
	return storage.HistoryThumbnail{Role: role, Ext: ".png", Data: encoded.Bytes()}
}

// HistoryThumbPath resolves a local cached parse-history thumbnail inside <DataDir>/thumbs/.
func (b *Backend) HistoryThumbPath(name string) (string, error) {
	if err := b.requireAnyLogin(); err != nil {
		return "", err
	}
	if b.history == nil {
		return "", fmt.Errorf("service: history store unavailable")
	}
	return b.history.ThumbPath(name)
}

// ListHistory returns the recent sanitized navigation history entries.
func (b *Backend) ListHistory() []storage.HistoryEntry {
	if b.requireAnyLogin() != nil {
		return nil
	}
	return b.history.List()
}

// ClearHistory clears the navigation history.
func (b *Backend) ClearHistory() error {
	if err := b.requireAnyLogin(); err != nil {
		return err
	}
	return b.history.Clear()
}

// RemoveHistory removes a single history entry by kind and id.
func (b *Backend) RemoveHistory(kind, id string) error {
	if err := b.requireAnyLogin(); err != nil {
		return err
	}
	return b.history.Remove(kind, id)
}

// RemoveHistoryForSite deletes a single recent-parse history item scoped to (siteID, kind, id).
func (b *Backend) RemoveHistoryForSite(siteID, kind, id string) error {
	if err := b.requireAnyLogin(); err != nil {
		return err
	}
	return b.history.RemoveBySite(siteID, kind, id)
}

// FetchImage fetches a whitelisted Bilibili, Douyin, Weibo, or X cover/avatar/post image without sending Cookie.
func (b *Backend) FetchImage(ctx context.Context, rawURL string) ([]byte, error) {
	if err := b.requireAnyLogin(); err != nil {
		return nil, err
	}
	imgSite := b.detectImageSite(rawURL)
	if err := b.requireSiteLogin(imgSite); err != nil {
		return nil, err
	}
	switch imgSite {
	case site.Douyin:
		data, _, err := b.douyin.FetchImage(ctx, rawURL)
		return data, err
	case site.Weibo:
		data, _, err := b.weibo.FetchImage(ctx, rawURL)
		return data, err
	case site.X:
		data, _, err := b.x.FetchImage(ctx, rawURL)
		return data, err
	case site.Bilibili:
		return b.bili.FetchImage(ctx, rawURL)
	default:
		return nil, &site.Error{Site: imgSite, Kind: site.ErrKindBadRequest, Message: "不支持的图片站点"}
	}
}

func (b *Backend) detectImageSite(rawURL string) site.ID {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return site.Bilibili
	}
	host := strings.ToLower(u.Hostname())
	if site.MatchDomainSuffix(host, site.DefaultXMediaHosts()) {
		return site.X
	}
	if site.MatchDomainSuffix(host, site.DefaultWeiboMediaHosts()) || site.IsWeiboLivePhotoInitialURL(rawURL) {
		return site.Weibo
	}
	if site.MatchDomainSuffix(host, site.DefaultDouyinMediaHosts()) {
		return site.Douyin
	}
	if id, ok := site.DetectHostSite(host); ok {
		return id
	}
	if host == "127.0.0.1" || host == "localhost" || host == "::1" {
		if b.x != nil {
			ep := b.x.Endpoints()
			for _, candidate := range []string{ep.HomeURL, ep.AccountSettings, ep.GraphQLBase} {
				if cu, cErr := url.Parse(candidate); cErr == nil && strings.EqualFold(cu.Host, u.Host) {
					if strings.HasPrefix(u.Path, "/bfs/") {
						return site.Bilibili
					}
					return site.X
				}
			}
		}
		if b.weibo != nil {
			ep := b.weibo.Endpoints()
			for _, candidate := range []string{ep.PCBasicInfo, ep.ProfileInfo, ep.StatusesShow} {
				if cu, cErr := url.Parse(candidate); cErr == nil && strings.EqualFold(cu.Host, u.Host) {
					if strings.HasPrefix(u.Path, "/bfs/") {
						return site.Bilibili
					}
					return site.Weibo
				}
			}
		}
		if b.douyin != nil {
			ep := b.douyin.Endpoints()
			for _, candidate := range []string{ep.ProfileSelf, ep.AwemeDetail, ep.LiveWebEnter} {
				if cu, cErr := url.Parse(candidate); cErr == nil && strings.EqualFold(cu.Host, u.Host) {
					if strings.HasPrefix(u.Path, "/bfs/") {
						return site.Bilibili
					}
					return site.Douyin
				}
			}
		}
		if strings.HasPrefix(u.Path, "/xcdn/") || strings.HasPrefix(u.Path, "/twimg/") ||
			strings.HasPrefix(u.Path, "/profile_images/") || strings.HasPrefix(u.Path, "/ext_tw_video_thumb/") ||
			strings.HasPrefix(u.Path, "/amplify_video_thumb/") || strings.HasPrefix(u.Path, "/tweet_video_thumb/") {
			return site.X
		}
		if strings.HasPrefix(u.Path, "/weibo") || strings.HasPrefix(u.Path, "/sinaimg/") || strings.HasPrefix(u.Path, "/weibocdn/") || strings.HasPrefix(u.Path, "/livephoto/") {
			return site.Weibo
		}
		if strings.HasPrefix(u.Path, "/douyin") || strings.HasPrefix(u.Path, "/obj/") || strings.HasPrefix(u.Path, "/tos-") {
			return site.Douyin
		}
		biliActive := b.cred != nil && b.cred.HasActiveCredential()
		dyActive := b.douyinCred != nil && b.douyinCred.HasActiveCredential()
		wbActive := b.weiboCred != nil && b.weiboCred.HasActiveCredential()
		xActive := b.xCred != nil && b.xCred.HasActiveCredential()
		if xActive && !biliActive && !dyActive && !wbActive {
			return site.X
		}
		if wbActive && !biliActive && !dyActive {
			return site.Weibo
		}
		if dyActive && !biliActive {
			return site.Douyin
		}
	}
	return site.Bilibili
}
