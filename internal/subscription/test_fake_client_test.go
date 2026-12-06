package subscription

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/chialecode/trace/internal/site"
)

type fakeBiliClient struct {
	authed          bool
	allowLocalhost  bool
	autoAllow       func() error
	autoStop        func(kind string)
	userVideos      func(ctx context.Context, mid int64, page, pageSize int, order, keyword string, tid ...int) (site.UserVideosPage, error)
	userDynamics    func(ctx context.Context, mid int64, offset string) (site.UserDynamicsPage, error)
	videoDetail     func(ctx context.Context, bvid string) (site.VideoDetail, error)
	dynamicDetail   func(ctx context.Context, dynID string) (site.DynamicItem, error)
	playURL         func(ctx context.Context, bvid string, cid int64, opts site.PlaySelectionOptions) (site.PlayPlan, error)
	danmakuXML      func(ctx context.Context, cid int64, duration int, opts site.DanmakuOptions) ([]byte, error)
	missingSubChaps func(ctx context.Context, bvid string, cid int64, includeAI bool, saved []string, fetchSubs ...bool) (site.PlayerPartExtras, error)
}

var (
	_ site.CreatorFeedClient   = (*fakeBiliClient)(nil)
	_ site.VideoDownloadClient = (*fakeBiliClient)(nil)
)

func (f *fakeBiliClient) SetAutomaticRequestHandlers(allow func() error, stop func(string)) {
	f.autoAllow = allow
	f.autoStop = stop
}

func (f *fakeBiliClient) HasAuth() bool {
	return f != nil && f.authed
}

func (f *fakeBiliClient) RequireAuth(endpoint string) error {
	if f == nil || !f.authed {
		return &site.Error{
			Site:     site.Bilibili,
			Kind:     site.ErrKindAuthRequired,
			Endpoint: endpoint,
			Message:  "当前处于未登录状态，请先扫码或导入 Cookie 登录哔哩哔哩",
		}
	}
	return nil
}

func (f *fakeBiliClient) AllowLocalhost() bool {
	return f != nil && f.allowLocalhost
}

func (f *fakeBiliClient) ReportAutomaticError(ctx context.Context, err error) {
	if f == nil || f.autoStop == nil || err == nil || site.AutomaticRequestSource(ctx) == "" {
		return
	}
	switch site.KindOf(err) {
	case site.ErrKindRiskControl, site.ErrKindRateLimited, site.ErrKindAuthRequired:
		f.autoStop(site.KindOf(err))
	}
}

func (f *fakeBiliClient) checkAutoAllow(ctx context.Context) error {
	if f != nil && f.autoAllow != nil && site.AutomaticRequestSource(ctx) != "" && !site.IsManualProbe(ctx) {
		return f.autoAllow()
	}
	return nil
}

func (f *fakeBiliClient) UserVideos(ctx context.Context, mid int64, page, pageSize int, order, keyword string, tid ...int) (site.UserVideosPage, error) {
	if err := f.checkAutoAllow(ctx); err != nil {
		return site.UserVideosPage{}, err
	}
	if f.userVideos == nil {
		return site.UserVideosPage{}, nil
	}
	res, err := f.userVideos(ctx, mid, page, pageSize, order, keyword, tid...)
	if err != nil {
		f.ReportAutomaticError(ctx, err)
	}
	return res, err
}

func (f *fakeBiliClient) UserDynamics(ctx context.Context, mid int64, offset string) (site.UserDynamicsPage, error) {
	if err := f.checkAutoAllow(ctx); err != nil {
		return site.UserDynamicsPage{}, err
	}
	if f.userDynamics == nil {
		return site.UserDynamicsPage{}, nil
	}
	res, err := f.userDynamics(ctx, mid, offset)
	if err != nil {
		f.ReportAutomaticError(ctx, err)
	}
	return res, err
}

func (f *fakeBiliClient) VideoDetail(ctx context.Context, bvid string) (site.VideoDetail, error) {
	if err := f.checkAutoAllow(ctx); err != nil {
		return site.VideoDetail{}, err
	}
	if f.videoDetail == nil {
		return site.VideoDetail{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "fake videoDetail unset"}
	}
	return f.videoDetail(ctx, bvid)
}

func (f *fakeBiliClient) DynamicDetail(ctx context.Context, dynID string) (site.DynamicItem, error) {
	if err := f.checkAutoAllow(ctx); err != nil {
		return site.DynamicItem{}, err
	}
	if f.dynamicDetail == nil {
		return site.DynamicItem{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "fake dynamicDetail unset"}
	}
	return f.dynamicDetail(ctx, dynID)
}

func (f *fakeBiliClient) PlayURL(ctx context.Context, bvid string, cid int64, opts site.PlaySelectionOptions) (site.PlayPlan, error) {
	if f.playURL == nil {
		return site.PlayPlan{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "fake playURL unset"}
	}
	return f.playURL(ctx, bvid, cid, opts)
}

func (f *fakeBiliClient) DanmakuXMLWithOptions(ctx context.Context, cid int64, duration int, opts site.DanmakuOptions) ([]byte, error) {
	if f.danmakuXML == nil {
		return nil, nil
	}
	return f.danmakuXML(ctx, cid, duration, opts)
}

func (f *fakeBiliClient) MissingSubtitlesAndChapters(ctx context.Context, bvid string, cid int64, includeAI bool, savedLanguages []string, fetchSubtitles ...bool) (site.PlayerPartExtras, error) {
	if f.missingSubChaps == nil {
		return site.PlayerPartExtras{}, nil
	}
	return f.missingSubChaps(ctx, bvid, cid, includeAI, savedLanguages, fetchSubtitles...)
}

func (f *fakeBiliClient) MediaHTTPClient() (*http.Client, time.Duration) {
	return &http.Client{}, 20 * time.Second
}

func (f *fakeBiliClient) ValidateMediaURL(raw string) error {
	return site.BilibiliMediaTransport(f.allowLocalhost).ValidateURL(raw)
}

func (f *fakeBiliClient) WrapMediaReader(rc io.ReadCloser) io.ReadCloser {
	return rc
}
