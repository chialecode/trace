package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
)

func (b *Backend) UserDynamicsPage(ctx context.Context, mid int64, offset string) (bilibili.UserDynamicsPage, error) {
	if err := b.requireSiteLogin(site.Bilibili); err != nil {
		return bilibili.UserDynamicsPage{}, err
	}
	res, err := b.bili.UserDynamics(b.manualProbeContext(ctx), mid, offset)
	err = b.finishManualSiteRequest(ctx, site.Bilibili, err)
	return res, err
}

func (b *Backend) UserVideosPage(ctx context.Context, mid int64, page int, opts ...UserVideosPageOptions) (bilibili.UserVideosPage, error) {
	if err := b.requireSiteLogin(site.Bilibili); err != nil {
		return bilibili.UserVideosPage{}, err
	}
	order := "pubdate"
	keyword := ""
	tid := 0
	if len(opts) > 0 {
		order = bilibili.NormalizeUserVideosOrder(opts[0].Order)
		keyword = strings.TrimSpace(opts[0].Keyword)
		if opts[0].TID > 0 {
			tid = opts[0].TID
		}
	}
	res, err := b.bili.UserVideos(b.manualProbeContext(ctx), mid, page, 30, order, keyword, tid)
	err = b.finishManualSiteRequest(ctx, site.Bilibili, err)
	if err == nil && page <= 1 && keyword == "" && tid == 0 {
		b.recordAccountWorks(site.Bilibili, strconv.FormatInt(mid, 10), res.Total)
	}
	return res, err
}

func (b *Backend) preferredDouyinCodec() string {
	dl := b.settings.Get().Download
	for _, c := range dl.CodecOrder {
		switch strings.ToLower(strings.TrimSpace(c)) {
		case "hevc", "h265", "bytevc1":
			return "hevc"
		case "avc", "h264":
			return "avc"
		}
	}
	if strings.EqualFold(dl.PreferredVideoCodec, "hevc") {
		return "hevc"
	}
	return "avc"
}

// DouyinWork fetches and maps a single Douyin video or image/mixed note post.
func (b *Backend) DouyinWork(ctx context.Context, awemeID string) (*DouyinWorkView, error) {
	if err := b.requireSiteLogin(site.Douyin); err != nil {
		return nil, err
	}
	codec := b.preferredDouyinCodec()
	detail, err := b.douyin.GetWorkDetail(b.manualProbeContext(ctx), awemeID, douyin.StreamSelectOptions{
		PreferredCodec: codec,
	})
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.Douyin, err)
		b.logError("DouyinWork", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.Douyin, nil)
	b.douyinWorkCache.put(detail, codec)
	var cached *library.ItemMetadata
	cacheKey := douyinCacheKeyForKind(detail.Kind, detail.ID)
	if cacheKey != "" {
		if item, ok, _ := b.lib.GetItem(cacheKey); ok {
			cached = &item
		}
	}
	if detail.Author.SecUID != "" && detail.Author.AvatarURL != "" {
		b.rememberAccountAvatar(string(site.Douyin), detail.Author.SecUID, detail.Author.AvatarURL)
	}
	if detail.Author.SecUID != "" && detail.Author.WebRID != "" {
		b.syncDouyinAccountWebRID(detail.Author.SecUID, detail.Author.WebRID)
	}
	return mapDouyinWorkView(detail, cached), nil
}

// DouyinUser fetches a Douyin creator's profile and maps optional live banner state.
func (b *Backend) DouyinUser(ctx context.Context, secUID string) (*DouyinUserView, error) {
	if err := b.requireSiteLogin(site.Douyin); err != nil {
		return nil, err
	}
	probeCtx := b.manualProbeContext(ctx)
	targetSecUID := strings.TrimSpace(secUID)
	if targetSecUID == "" || strings.EqualFold(targetSecUID, "self") || targetSecUID == "/user/self" {
		targetSecUID = b.douyinCred.Status().SecUID
		if targetSecUID == "" {
			selfProf, sErr := b.douyin.GetSelfProfile(probeCtx)
			if sErr != nil {
				return nil, b.finishManualSiteRequest(ctx, site.Douyin, sErr)
			}
			targetSecUID = selfProf.SecUID
		}
	}
	prof, err := b.douyin.GetUserProfile(probeCtx, targetSecUID)
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.Douyin, err)
		b.logError("DouyinUser", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.Douyin, nil)
	if b.subs != nil {
		_ = b.subs.UpdateAccountSnapshot(string(site.Douyin), prof.SecUID, prof.Nickname, prof.AvatarURL, prof.UniqueID)
	}
	if prof.SecUID != "" && prof.AvatarURL != "" {
		b.rememberAccountAvatar(string(site.Douyin), prof.SecUID, prof.AvatarURL)
	}
	b.recordAccountWorks(site.Douyin, prof.SecUID, prof.AwemeCount)
	if prof.WebRID != "" {
		b.syncDouyinAccountWebRID(prof.SecUID, prof.WebRID)
	}
	if b.live != nil && (prof.WebRID != "" || prof.RoomID != "") {
		b.live.ObserveAccountLiveHint(site.Douyin, prof.SecUID, prof.WebRID, prof.RoomID)
	}
	var liveState *LiveAccountState
	if prof.LiveStatus == 1 {
		st := LiveAccountState{
			Site:       string(site.Douyin),
			AccountKey: formatAccountKey(site.Douyin, prof.SecUID),
			UID:        prof.SecUID,
			RoomID:     prof.RoomID,
			WebRID:     prof.WebRID,
			Uname:      prof.Nickname,
			Face:       prof.AvatarURL,
			LiveStatus: 1,
			StatusText: "直播中",
			Transport:  string(site.LiveTransportHTTPFLV),
		}
		if prof.RoomID != "" {
			st.RecordingKey = "douyin:live:" + prof.RoomID
		}
		if prof.WebRID != "" && b.live != nil {
			if rs, lErr := b.live.CheckAccountLiveStatus(ctx, site.Douyin, prof.SecUID, prof.WebRID, false); lErr == nil {
				mapped := mapRoomToAccountState(rs)
				if mapped.Uname == "" {
					mapped.Uname = prof.Nickname
				}
				if mapped.Face == "" {
					mapped.Face = prof.AvatarURL
				}
				st = mapped
			}
		}
		liveState = &st
	}
	return mapDouyinUserView(prof, liveState), nil
}

// DouyinUserWorks fetches one paginated grid page of a Douyin creator's works.
func (b *Backend) DouyinUserWorks(ctx context.Context, secUID, cursor string) (*DouyinUserWorksPage, error) {
	page, _, err := b.douyinUserWorks(ctx, secUID, cursor, nil)
	return page, err
}

func (b *Backend) douyinUserWorks(ctx context.Context, secUID, cursor string, known *douyin.UserProfile) (*DouyinUserWorksPage, []douyin.WorkDetail, error) {
	if err := b.requireSiteLogin(site.Douyin); err != nil {
		return nil, nil, err
	}
	cleanCursor := strings.TrimSpace(cursor)
	codec := b.preferredDouyinCodec()
	page, err := b.douyin.ListUserPosts(b.manualProbeContext(ctx), douyin.UserPostsRequest{
		SecUID:            strings.TrimSpace(secUID),
		MaxCursor:         cleanCursor,
		KnownProfile:      known,
		CrossCheckProfile: known == nil && (cleanCursor == "" || cleanCursor == "0"),
		StreamOptions:     douyin.StreamSelectOptions{PreferredCodec: codec},
	})
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.Douyin, err)
		b.logError("DouyinUserWorks", err)
		return nil, nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.Douyin, nil)
	cards := make([]DouyinWorkCardDTO, 0, len(page.Works))
	for i := range page.Works {
		b.douyinWorkCache.put(&page.Works[i], codec)
		cards = append(cards, mapDouyinWorkCard(page.Works[i]))
	}
	return &DouyinUserWorksPage{
		Works:                  cards,
		NextCursor:             page.NextCursor,
		HasMore:                page.HasMore,
		EmptyFollowupSuggested: page.EmptyFollowupSuggested,
		UncertainEmpty:         page.UncertainEmpty,
		UncertainReason:        page.UncertainReason,
	}, page.Works, nil
}

// WeiboPost fetches and maps a single Weibo post by mid or mblogid.
func (b *Backend) WeiboPost(ctx context.Context, mid string) (*WeiboPostView, error) {
	if err := b.requireSiteLogin(site.Weibo); err != nil {
		return nil, err
	}
	codec := b.preferredWeiboCodec()
	maxRes := b.currentWeiboMaxResolution()
	removeWM := b.weiboRemoveWatermarkEnabled()
	post, err := b.weibo.GetPost(b.manualProbeContext(ctx), strings.TrimSpace(mid), weibo.PostOptions{
		StreamOptions: weibo.StreamSelectOptions{
			PreferredCodec: codec,
			MaxResolution:  maxRes,
		},
	})
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.Weibo, err)
		b.logError("WeiboPost", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.Weibo, nil)
	b.rememberWeiboPostAvatars(post)
	b.weiboPostCache.put(post, codec, maxRes, removeWM)
	cacheKey := weibo.PostItemKey(post.Mid)
	var cached *library.ItemMetadata
	if item, ok, _ := b.lib.GetItem(cacheKey); ok {
		cached = &item
	}
	st := b.States([]string{cacheKey})[cacheKey]
	return mapWeiboPostView(post, cached, st), nil
}

// WeiboPostEditHistory fetches historical edit revisions for an edited Weibo
// post via GET /ajax/statuses/editHistory?mid=<mid>&page=<p>, honoring DEC-089
// manual probe recovery and populating the short-lived in-memory edit-history
// cache so subsequent caching reuses it with zero duplicate requests (DEC-094).
func (b *Backend) WeiboPostEditHistory(ctx context.Context, mid string) ([]WeiboEditRevisionDTO, error) {
	if err := b.requireSiteLogin(site.Weibo); err != nil {
		return nil, err
	}
	cleanMid := strings.TrimSpace(mid)
	revs, err := b.weibo.GetEditHistory(b.manualProbeContext(ctx), cleanMid)
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.Weibo, err)
		b.logError("WeiboPostEditHistory", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.Weibo, nil)
	if b.weiboPostCache != nil && len(revs) > 0 {
		b.weiboPostCache.putEditHistory(cleanMid, revs)
		if numMid, mErr := weibo.MblogIDToMid(cleanMid); mErr == nil && numMid != "" && numMid != cleanMid {
			b.weiboPostCache.putEditHistory(numMid, revs)
		}
	}
	return mapWeiboEditRevisions(revs), nil
}

// WeiboVideo fetches a standalone 1034:<id> Weibo video page.
// If the video resolves to a host Weibo post, HostPost is populated and CacheKey normalizes to weibo:dynamic:<mid>;
// otherwise CacheKey is weibo:video:<oid_underscored>.
func (b *Backend) WeiboVideo(ctx context.Context, oid string) (*WeiboVideoView, error) {
	if err := b.requireSiteLogin(site.Weibo); err != nil {
		return nil, err
	}
	codec := b.preferredWeiboCodec()
	maxRes := b.currentWeiboMaxResolution()
	removeWM := b.weiboRemoveWatermarkEnabled()
	vr, err := b.weibo.GetVideo(b.manualProbeContext(ctx), strings.TrimSpace(oid), weibo.PostOptions{
		StreamOptions: weibo.StreamSelectOptions{
			PreferredCodec: codec,
			MaxResolution:  maxRes,
		},
	})
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.Weibo, err)
		b.logError("WeiboVideo", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.Weibo, nil)
	if vr.HostPost != nil {
		b.rememberWeiboPostAvatars(vr.HostPost)
		b.weiboPostCache.put(vr.HostPost, codec, maxRes, removeWM)
		hostKey := weibo.PostItemKey(vr.HostPost.Mid)
		var cached *library.ItemMetadata
		if item, ok, _ := b.lib.GetItem(hostKey); ok {
			cached = &item
		}
		st := b.States([]string{hostKey})[hostKey]
		hostView := mapWeiboPostView(vr.HostPost, cached, st)
		return &WeiboVideoView{
			ObjectID:     vr.ObjectID,
			HostMid:      vr.HostPost.Mid,
			HostPost:     hostView,
			Title:        firstNonEmpty(vr.Title, weiboPostSummaryTitle(hostView)),
			AuthorUID:    firstNonEmpty(vr.AuthorUID, hostView.Author.UID),
			AuthorName:   firstNonEmpty(vr.AuthorName, hostView.Author.ScreenName),
			Video:        mapWeiboVideoDTO(vr.Video),
			CanonicalURL: firstNonEmpty(hostView.CanonicalURL, vr.CanonicalURL),
			CacheKey:     hostView.CacheKey,
			CacheState:   hostView.CacheState,
			CachedItem:   hostView.CachedItem,
		}, nil
	}
	videoKey := weibo.VideoItemKey(vr.ObjectID)
	var cached *library.ItemMetadata
	if item, ok, _ := b.lib.GetItem(videoKey); ok {
		cached = &item
	}
	st := b.States([]string{videoKey})[videoKey]
	return &WeiboVideoView{
		ObjectID:     vr.ObjectID,
		HostMid:      vr.HostMid,
		Title:        vr.Title,
		AuthorUID:    vr.AuthorUID,
		AuthorName:   vr.AuthorName,
		Video:        mapWeiboVideoDTO(vr.Video),
		CanonicalURL: vr.CanonicalURL,
		CacheKey:     videoKey,
		CacheState:   st,
		CachedItem:   cached,
	}, nil
}

// WeiboUser fetches a Weibo creator's profile, saves statuses_count into account_works,
// and refreshes the local avatar cache for subscribed accounts.
func (b *Backend) WeiboUser(ctx context.Context, uid string) (*WeiboUserView, error) {
	if err := b.requireSiteLogin(site.Weibo); err != nil {
		return nil, err
	}
	probeCtx := b.manualProbeContext(ctx)
	targetUID := strings.TrimSpace(uid)
	if targetUID == "" || strings.EqualFold(targetUID, "self") {
		targetUID = b.weiboCred.Status().UID
		if targetUID == "" {
			selfProf, sErr := b.weibo.GetSelfProfile(probeCtx)
			if sErr != nil {
				return nil, b.finishManualSiteRequest(ctx, site.Weibo, sErr)
			}
			targetUID = selfProf.UID
		}
	}
	prof, err := b.weibo.GetUserProfile(probeCtx, targetUID)
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.Weibo, err)
		b.logError("WeiboUser", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.Weibo, nil)
	if b.subs != nil {
		_ = b.subs.UpdateAccountSnapshot(string(site.Weibo), prof.UID, prof.ScreenName, prof.AvatarURL, "")
	}
	if prof.UID != "" && prof.AvatarURL != "" {
		b.rememberAccountAvatar(string(site.Weibo), prof.UID, prof.AvatarURL)
	}
	b.recordAccountWorks(site.Weibo, prof.UID, prof.StatusesCount)
	return mapWeiboUserView(prof), nil
}

// WeiboUserPosts fetches one paginated timeline page for a Weibo creator.
// Cursor encodes (page, since_id) via weibo.FormatCursor / weibo.ParseCursor.
func (b *Backend) WeiboUserPosts(ctx context.Context, uid, cursor string) (*WeiboUserPostsPage, error) {
	page, _, err := b.weiboUserPosts(ctx, uid, cursor, weibo.FeatureAll, nil)
	return page, err
}

func (b *Backend) weiboUserPosts(
	ctx context.Context,
	uid, cursor string,
	feature int,
	known *weibo.UserProfile,
) (*WeiboUserPostsPage, []weibo.Post, error) {
	if err := b.requireSiteLogin(site.Weibo); err != nil {
		return nil, nil, err
	}
	pageNum, sinceID := weibo.ParseCursor(cursor)
	codec := b.preferredWeiboCodec()
	maxRes := b.currentWeiboMaxResolution()
	page, err := b.weibo.GetUserPosts(b.manualProbeContext(ctx), weibo.UserPostsRequest{
		UID:               strings.TrimSpace(uid),
		Page:              pageNum,
		SinceID:           sinceID,
		Feature:           feature,
		KnownProfile:      known,
		CrossCheckProfile: known == nil && pageNum == 1,
		StreamOptions: weibo.StreamSelectOptions{
			PreferredCodec: codec,
			MaxResolution:  maxRes,
		},
	})
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.Weibo, err)
		b.logError("WeiboUserPosts", err)
		return nil, nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.Weibo, nil)
	keys := make([]string, 0, len(page.Posts))
	for i := range page.Posts {
		if page.Posts[i].Mid != "" {
			keys = append(keys, weibo.PostItemKey(page.Posts[i].Mid))
		}
	}
	var states map[string]library.DotState
	if len(keys) > 0 {
		states = b.States(keys)
	}
	ownerUID := strings.TrimSpace(uid)
	if normUID, uErr := site.NormalizeUID(site.Weibo, ownerUID); uErr == nil {
		ownerUID = normUID
	}
	ownerName := ""
	if known != nil {
		ownerName = strings.TrimSpace(known.ScreenName)
	}
	if ownerName == "" && page.Author != nil {
		ownerName = strings.TrimSpace(page.Author.ScreenName)
	}
	if ownerName == "" && ownerUID != "" {
		ownerName = b.resolveWeiboForwarderHintName(ownerUID, "", "")
	}

	removeWM := b.weiboRemoveWatermarkEnabled()
	views := make([]WeiboPostView, 0, len(page.Posts))
	for i := range page.Posts {
		p := &page.Posts[i]
		b.weiboPostCache.put(p, codec, maxRes, removeWM)
		k := weibo.PostItemKey(p.Mid)
		v := *mapWeiboPostView(p, nil, states[k])
		if ownerUID != "" && (p.IsRetweet || p.IsFastRetweet || p.Author.UID != ownerUID) {
			v.ForwarderHintUID = ownerUID
			v.ForwarderHintName = ownerName
		}
		views = append(views, v)
	}
	nextCursor := ""
	if page.HasMore {
		nextCursor = weibo.FormatCursor(page.NextPage, page.NextSinceID)
	}
	totalWorks := page.Total
	if totalWorks == 0 && known != nil && known.StatusesCount > 0 {
		totalWorks = known.StatusesCount
	}
	if totalWorks == 0 && page.Author != nil && page.Author.StatusesCount > 0 {
		totalWorks = page.Author.StatusesCount
	}
	if pageNum == 1 && totalWorks > 0 {
		if normUID, uErr := site.NormalizeUID(site.Weibo, uid); uErr == nil {
			b.recordAccountWorks(site.Weibo, normUID, totalWorks)
		}
	}
	return &WeiboUserPostsPage{
		Posts:             views,
		Page:              page.Page,
		NextCursor:        nextCursor,
		HasMore:           page.HasMore,
		BottomTipsVisible: page.BottomTipsVisible,
		BottomTipsText:    page.BottomTipsText,
		UncertainEmpty:    page.UncertainEmpty,
		UncertainReason:   page.UncertainReason,
		TotalWorks:        totalWorks,
	}, page.Posts, nil
}

func weiboPostSummaryTitle(pv *WeiboPostView) string {
	if pv == nil {
		return ""
	}
	raw := firstNonEmpty(pv.Text, pv.TextRaw)
	if raw == "" && pv.Video != nil {
		raw = pv.Video.Title
	}
	if raw == "" && pv.Card != nil {
		raw = pv.Card.Title
	}
	if raw == "" && pv.Retweeted != nil {
		raw = firstNonEmpty(pv.Retweeted.Text, pv.Retweeted.TextRaw)
	}
	return trimQueueSummaryTitle(firstNonEmpty(raw, "微博 "+pv.Mid))
}

func weiboPostPublicCoverURL(pv *WeiboPostView) string {
	if pv == nil {
		return ""
	}
	for _, img := range pv.Images {
		if u := weibo.SafePublicImageURL(firstNonEmpty(img.PublicPreviewURL, img.ImageURL)); u != "" {
			return u
		}
	}
	if pv.Video != nil {
		if u := weibo.SafePublicImageURL(firstNonEmpty(pv.Video.PublicCoverURL, pv.Video.CoverURL)); u != "" {
			return u
		}
	}
	if pv.Card != nil {
		if u := weibo.SafePublicImageURL(pv.Card.CoverURL); u != "" {
			return u
		}
	}
	if pv.Retweeted != nil {
		return weiboPostPublicCoverURL(pv.Retweeted)
	}
	return ""
}

func weiboPostThumbCoverURL(pv *WeiboPostView) string {
	if pv == nil {
		return ""
	}
	for _, img := range pv.Images {
		if u := firstNonEmpty(img.ImageURL, img.PublicPreviewURL); u != "" {
			return u
		}
	}
	if pv.Video != nil {
		if u := firstNonEmpty(pv.Video.CoverURL, pv.Video.PublicCoverURL); u != "" {
			return u
		}
	}
	if pv.Card != nil && pv.Card.CoverURL != "" {
		return pv.Card.CoverURL
	}
	if pv.Retweeted != nil {
		return weiboPostThumbCoverURL(pv.Retweeted)
	}
	return ""
}

func weiboPostDuration(pv *WeiboPostView) int {
	if pv == nil {
		return 0
	}
	if pv.Video != nil && pv.Video.DurationSec > 0 {
		return pv.Video.DurationSec
	}
	for _, img := range pv.Images {
		if img.DurationSec > 0 {
			return img.DurationSec
		}
	}
	if pv.Retweeted != nil {
		return weiboPostDuration(pv.Retweeted)
	}
	return 0
}

func weiboVideoPublicCoverURL(v *WeiboVideoDTO) string {
	if v == nil {
		return ""
	}
	return weibo.SafePublicImageURL(firstNonEmpty(v.PublicCoverURL, v.CoverURL))
}

func weiboVideoThumbCoverURL(v *WeiboVideoDTO) string {
	if v == nil {
		return ""
	}
	return firstNonEmpty(v.CoverURL, v.PublicCoverURL)
}

func weiboVideoDuration(v *WeiboVideoDTO) int {
	if v == nil {
		return 0
	}
	return v.DurationSec
}

// XPost fetches and maps a single X post by Snowflake status_id via GraphQL TweetDetail.
func (b *Backend) XPost(ctx context.Context, statusID string) (*XPostDTO, error) {
	if err := b.requireSiteLogin(site.X); err != nil {
		return nil, err
	}
	post, err := b.x.GetPost(b.manualProbeContext(ctx), strings.TrimSpace(statusID))
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.X, err)
		b.logError("XPost", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.X, nil)
	b.rememberXPostAvatars(post)
	b.xPostCache.put(post, true)
	cacheKey := x.PostItemKey(post.ID)
	var cached *library.ItemMetadata
	if item, ok, _ := b.lib.GetItem(cacheKey); ok {
		cached = &item
	}
	st := b.States([]string{cacheKey})[cacheKey]
	return mapXPostDTO(post, cached, st), nil
}

// XUser fetches an X creator's profile by permanent rest_id (or "self"), updates
// subscription snapshots & statuses_count, and attaches local subscription ownership.
func (b *Backend) XUser(ctx context.Context, restID string) (*XUserDTO, error) {
	if err := b.requireSiteLogin(site.X); err != nil {
		return nil, err
	}
	probeCtx := b.xProfileProbeContext(ctx)
	targetUID := strings.TrimSpace(restID)
	if targetUID == "" || strings.EqualFold(targetUID, "self") {
		targetUID = b.xCred.Status().UID
		if targetUID == "" {
			selfProf, sErr := b.x.GetSelfProfile(probeCtx)
			if sErr != nil {
				return nil, b.finishManualSiteRequest(ctx, site.X, sErr)
			}
			targetUID = selfProf.RestID
		}
	}
	prof, err := b.x.GetUserByRestId(probeCtx, targetUID)
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.X, err)
		b.logError("XUser", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.X, nil)
	return b.finalizeXUserProfile(prof), nil
}

// XUserByScreenName resolves an X creator's profile by mutable @screen_name.
func (b *Backend) XUserByScreenName(ctx context.Context, screenName string) (*XUserDTO, error) {
	if err := b.requireSiteLogin(site.X); err != nil {
		return nil, err
	}
	prof, err := b.x.GetUserByScreenName(b.xProfileProbeContext(ctx), strings.TrimSpace(screenName))
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.X, err)
		b.logError("XUserByScreenName", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.X, nil)
	return b.finalizeXUserProfile(prof), nil
}

func (b *Backend) finalizeXUserProfile(prof *x.UserProfile) *XUserDTO {
	if prof == nil {
		return nil
	}
	displayName := firstNonEmpty(prof.Name, prof.ScreenName, prof.RestID)
	if b.subs != nil {
		_ = b.subs.UpdateAccountSnapshot(string(site.X), prof.RestID, displayName, prof.AvatarURL, prof.ScreenName)
	}
	if prof.RestID != "" && prof.AvatarURL != "" {
		b.rememberAccountAvatar(string(site.X), prof.RestID, prof.AvatarURL)
	}
	b.recordAccountWorks(site.X, prof.RestID, prof.StatusesCount)
	var ownerSubID, ownerSubName string
	if sub, ok := b.OwnerOfAccount(string(site.X), prof.RestID); ok {
		ownerSubID = sub.ID
		ownerSubName = sub.Name
	}
	return mapXUserDTO(prof, ownerSubID, ownerSubName)
}

// XUserPosts fetches one paginated timeline page for an X creator via GraphQL UserTweets.
func (b *Backend) XUserPosts(ctx context.Context, restID, cursor string) (*XUserPostsPageDTO, error) {
	page, _, err := b.xUserTabPosts(ctx, restID, x.ProfileTabPosts, cursor, nil)
	return page, err
}

// XUserTabPosts fetches one paginated timeline page for an X creator's profile tab
// ("posts" | "replies" | "media" | "highlights") by numeric rest_id or @screen_name,
// honoring DEC-089 manual probe recovery when X is in backoff and per-operation rate-limit
// braking otherwise (DEC-092).
func (b *Backend) XUserTabPosts(ctx context.Context, uidOrHandle, tab, cursor string) (*XUserPostsPageDTO, error) {
	page, _, err := b.xUserTabPosts(ctx, uidOrHandle, tab, cursor, nil)
	return page, err
}

func (b *Backend) xUserPosts(
	ctx context.Context,
	restID, cursor string,
	known *x.UserProfile,
) (*XUserPostsPageDTO, []x.Post, error) {
	return b.xUserTabPosts(ctx, restID, x.ProfileTabPosts, cursor, known)
}

func (b *Backend) xUserTabPosts(
	ctx context.Context,
	uidOrHandle, tab, cursor string,
	known *x.UserProfile,
) (*XUserPostsPageDTO, []x.Post, error) {
	normTab, ok := x.NormalizeProfileTab(tab)
	if !ok {
		return nil, nil, &site.Error{
			Site:    site.X,
			Kind:    site.ErrKindBadRequest,
			Message: fmt.Sprintf("不支持的 X 用户页标签: %s", strings.TrimSpace(tab)),
		}
	}
	if err := b.requireSiteLogin(site.X); err != nil {
		return nil, nil, err
	}

	// Honor DEC-089 single manual probe recovery when X is in site-wide backoff,
	// while preserving per-operation x-rate-limit-remaining <= 1 proactive braking
	// (especially for the tight 50/15min UserTweets / UserHighlightsTweets buckets)
	// during normal operation.
	callCtx := ctx
	if site.AutomaticRequestSource(ctx) == "" && b.subs != nil {
		if inBackoff, _ := b.subs.IsSiteInBackoff(string(site.X)); inBackoff {
			callCtx = x.WithBypassProfileCache(b.manualProbeContext(ctx))
		}
	}

	rawTarget := strings.TrimSpace(uidOrHandle)
	restID := rawTarget
	if normUID, uErr := site.NormalizeUID(site.X, rawTarget); uErr == nil {
		restID = normUID
	} else if rawTarget != "" {
		prof, sErr := b.x.GetUserByScreenName(callCtx, rawTarget)
		if sErr != nil {
			sErr = b.finishManualSiteRequest(ctx, site.X, sErr)
			b.logError("XUserTabPosts.ResolveHandle", sErr)
			return nil, nil, sErr
		}
		if known == nil {
			known = prof
		}
		restID = prof.RestID
	}

	cleanCursor := strings.TrimSpace(cursor)
	crossCheck := known == nil && cleanCursor == "" && (normTab == x.ProfileTabPosts || normTab == x.ProfileTabReplies)
	page, err := b.x.GetUserTabTweets(callCtx, x.UserTweetsRequest{
		RestID:            restID,
		Tab:               normTab,
		Cursor:            cleanCursor,
		KnownProfile:      known,
		CrossCheckProfile: crossCheck,
	})
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.X, err)
		b.logError("XUserTabPosts", err)
		return nil, nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.X, nil)
	keys := make([]string, 0, len(page.Posts))
	for i := range page.Posts {
		if page.Posts[i].ID != "" {
			keys = append(keys, x.PostItemKey(page.Posts[i].ID))
		}
	}
	var states map[string]library.DotState
	if len(keys) > 0 {
		states = b.States(keys)
	}
	ownerUID := strings.TrimSpace(restID)
	if normUID, uErr := site.NormalizeUID(site.X, ownerUID); uErr == nil {
		ownerUID = normUID
	}
	ownerName := ""
	if known != nil {
		ownerName = formatXDisplayName(known.Name, known.ScreenName)
	}
	if ownerName == "" && page.Author != nil {
		ownerName = formatXDisplayName(page.Author.Name, page.Author.ScreenName)
	}
	if ownerName == "" && ownerUID != "" {
		ownerName = b.resolveXForwarderHintName(ownerUID, "", "")
	}

	views := make([]XPostDTO, 0, len(page.Posts))
	for i := range page.Posts {
		p := &page.Posts[i]
		b.xPostCache.put(p, false)
		k := x.PostItemKey(p.ID)
		v := *mapXPostDTO(p, nil, states[k])
		if ownerUID != "" && (p.IsRetweet || p.IsQuote || p.Author.RestID != ownerUID) {
			v.ForwarderHintUID = ownerUID
			v.ForwarderHintName = ownerName
		}
		views = append(views, v)
	}
	var authorDTO *XAuthorDTO
	if page.Author != nil {
		a := mapXAuthorDTO(*page.Author)
		authorDTO = &a
	}
	totalWorks := 0
	if known != nil && known.StatusesCount > 0 {
		totalWorks = known.StatusesCount
	}
	if totalWorks == 0 && page.Author != nil && page.Author.StatusesCount > 0 {
		totalWorks = page.Author.StatusesCount
	}
	if cleanCursor == "" && totalWorks > 0 && ownerUID != "" {
		b.recordAccountWorks(site.X, ownerUID, totalWorks)
	}
	bottomTipsText := strings.TrimSpace(page.BottomTipsText)
	bottomTipsVisible := page.BottomTipsVisible
	if page.ReachedVisibleLimit && bottomTipsText == "" {
		bottomTipsText = x.VisibleTimelineLimitText
		bottomTipsVisible = true
	}
	nextCursor := ""
	if page.HasMore {
		nextCursor = page.NextCursor
	}
	return &XUserPostsPageDTO{
		Tab:                 normTab,
		Posts:               views,
		NextCursor:          nextCursor,
		HasMore:             page.HasMore,
		ReachedVisibleLimit: page.ReachedVisibleLimit,
		BottomTipsVisible:   bottomTipsVisible,
		BottomTipsText:      bottomTipsText,
		UncertainEmpty:      page.UncertainEmpty,
		UncertainReason:     page.UncertainReason,
		Author:              authorDTO,
		TotalWorks:          totalWorks,
	}, page.Posts, nil
}

func (b *Backend) xProfileProbeContext(ctx context.Context) context.Context {
	probeCtx := b.manualProbeContext(ctx)
	if b != nil && b.subs != nil {
		if inBackoff, _ := b.subs.IsSiteInBackoff(string(site.X)); inBackoff {
			return x.WithBypassProfileCache(probeCtx)
		}
	}
	return probeCtx
}

func (b *Backend) xManualCallContext(ctx context.Context) context.Context {
	if site.AutomaticRequestSource(ctx) == "" && b.subs != nil {
		if inBackoff, _ := b.subs.IsSiteInBackoff(string(site.X)); inBackoff {
			return x.WithBypassProfileCache(b.manualProbeContext(ctx))
		}
	}
	return ctx
}

// OpenXList fetches read-only metadata for a public X List by numeric list ID (DEC-093).
func (b *Backend) OpenXList(ctx context.Context, listID string) (*XListDTO, error) {
	if err := b.requireSiteLogin(site.X); err != nil {
		return nil, err
	}
	ls, err := b.x.GetListByRestId(b.xManualCallContext(ctx), strings.TrimSpace(listID))
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.X, err)
		b.logError("OpenXList", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.X, nil)
	if ls.Creator.RestID != "" && ls.Creator.AvatarURL != "" {
		b.rememberAccountAvatar(string(site.X), ls.Creator.RestID, ls.Creator.AvatarURL)
	}
	return mapXListDTO(ls), nil
}

// XListTweets fetches one paginated page of latest tweets in a public X List (DEC-093).
// Read-only; populates in-memory xPostCache for manual single/batch caching.
func (b *Backend) XListTweets(ctx context.Context, listID, cursor string) (*XListTweetsPageDTO, error) {
	if err := b.requireSiteLogin(site.X); err != nil {
		return nil, err
	}
	page, err := b.x.GetListTweets(b.xManualCallContext(ctx), strings.TrimSpace(listID), strings.TrimSpace(cursor), nil)
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.X, err)
		b.logError("XListTweets", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.X, nil)
	keys := make([]string, 0, len(page.Posts))
	for i := range page.Posts {
		if page.Posts[i].ID != "" {
			keys = append(keys, x.PostItemKey(page.Posts[i].ID))
		}
	}
	var states map[string]library.DotState
	if len(keys) > 0 {
		states = b.States(keys)
	}
	views := make([]XPostDTO, 0, len(page.Posts))
	for i := range page.Posts {
		p := &page.Posts[i]
		b.rememberXPostAvatars(p)
		b.xPostCache.put(p, false)
		k := x.PostItemKey(p.ID)
		views = append(views, *mapXPostDTO(p, nil, states[k]))
	}
	nextCursor := ""
	if page.HasMore {
		nextCursor = page.NextCursor
	}
	return &XListTweetsPageDTO{
		ListID:     page.ListID,
		Posts:      views,
		NextCursor: nextCursor,
		HasMore:    page.HasMore,
	}, nil
}

// XListMembers fetches one paginated page of members in a public X List,
// annotated with local TRACE subscription ownership (DEC-093).
func (b *Backend) XListMembers(ctx context.Context, listID, cursor string) (*XListMembersPageDTO, error) {
	if err := b.requireSiteLogin(site.X); err != nil {
		return nil, err
	}
	page, err := b.x.GetListMembers(b.xManualCallContext(ctx), strings.TrimSpace(listID), strings.TrimSpace(cursor), nil)
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.X, err)
		b.logError("XListMembers", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.X, nil)
	members := make([]XListMemberDTO, 0, len(page.Members))
	for _, u := range page.Members {
		if u.RestID != "" && u.AvatarURL != "" {
			b.rememberAccountAvatar(string(site.X), u.RestID, u.AvatarURL)
		}
		var ownerSubID, ownerSubName string
		if sub, ok := b.OwnerOfAccount(string(site.X), u.RestID); ok {
			ownerSubID = sub.ID
			ownerSubName = sub.Name
		}
		members = append(members, mapXListMemberDTO(u, ownerSubID, ownerSubName))
	}
	nextCursor := ""
	if page.HasMore {
		nextCursor = page.NextCursor
	}
	return &XListMembersPageDTO{
		ListID:     page.ListID,
		Members:    members,
		NextCursor: nextCursor,
		HasMore:    page.HasMore,
	}, nil
}

// XUserLists fetches the public X Lists owned/followed by an X creator (by rest_id or @handle, DEC-093).
func (b *Backend) XUserLists(ctx context.Context, uidOrHandle string) (*XUserListsPageDTO, error) {
	if err := b.requireSiteLogin(site.X); err != nil {
		return nil, err
	}
	callCtx := b.xManualCallContext(ctx)
	rawTarget := strings.TrimSpace(uidOrHandle)
	restID := rawTarget
	if normUID, uErr := site.NormalizeUID(site.X, rawTarget); uErr == nil {
		restID = normUID
	} else if rawTarget != "" {
		prof, sErr := b.x.GetUserByScreenName(callCtx, rawTarget)
		if sErr != nil {
			sErr = b.finishManualSiteRequest(ctx, site.X, sErr)
			b.logError("XUserLists.ResolveHandle", sErr)
			return nil, sErr
		}
		restID = prof.RestID
	}
	page, err := b.x.GetUserLists(callCtx, restID, "", nil)
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.X, err)
		b.logError("XUserLists", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.X, nil)
	lists := make([]XListDTO, 0, len(page.Lists))
	for i := range page.Lists {
		if mapped := mapXListDTO(&page.Lists[i]); mapped != nil {
			lists = append(lists, *mapped)
		}
	}
	return &XUserListsPageDTO{
		UserRestID: restID,
		Lists:      lists,
		NextCursor: page.NextCursor,
		HasMore:    page.HasMore,
	}, nil
}

func formatXListHistorySubtitle(lv *XListDTO) string {
	if lv == nil {
		return ""
	}
	var parts []string
	if creator := formatXDisplayName(lv.Creator.Name, lv.Creator.ScreenName); creator != "" {
		parts = append(parts, creator)
	}
	if lv.MemberCount > 0 {
		parts = append(parts, fmt.Sprintf("%d 位成员", lv.MemberCount))
	}
	if len(parts) == 0 && strings.TrimSpace(lv.Description) != "" {
		return strings.TrimSpace(lv.Description)
	}
	return strings.Join(parts, " · ")
}

func formatXDisplayName(name, screenName string) string {
	name = strings.TrimSpace(name)
	handle := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(screenName), "@"))
	switch {
	case name != "" && handle != "":
		if strings.EqualFold(name, handle) || strings.EqualFold(name, "@"+handle) {
			return "@" + handle
		}
		return name + " (@" + handle + ")"
	case name != "":
		return name
	case handle != "":
		return "@" + handle
	default:
		return ""
	}
}

func xPostAuthorDisplayName(a XAuthorDTO) string {
	return firstNonEmpty(formatXDisplayName(a.Name, a.ScreenName), a.RestID)
}

func xPostSummaryTitle(pv *XPostDTO) string {
	if pv == nil {
		return ""
	}
	if pv.Article != nil && strings.TrimSpace(pv.Article.Title) != "" {
		return trimQueueSummaryTitle(strings.TrimSpace(pv.Article.Title))
	}
	raw := strings.TrimSpace(pv.Text)
	if raw == "" && pv.Card != nil {
		raw = strings.TrimSpace(pv.Card.Title)
	}
	if raw == "" && pv.Retweeted != nil {
		raw = strings.TrimSpace(pv.Retweeted.Text)
	}
	if raw == "" && pv.Quoted != nil {
		raw = strings.TrimSpace(pv.Quoted.Text)
	}
	return trimQueueSummaryTitle(firstNonEmpty(raw, "X 帖子 "+pv.ID))
}

func xPostPublicCoverURL(pv *XPostDTO) string {
	if pv == nil {
		return ""
	}
	if pv.Article != nil {
		if pv.Article.Cover != nil {
			if u := x.SafePublicImageURL(firstNonEmpty(pv.Article.Cover.PublicPreviewURL, pv.Article.Cover.ImageURL)); u != "" {
				return u
			}
		}
		for _, blk := range pv.Article.Blocks {
			if blk.Image != nil {
				if u := x.SafePublicImageURL(firstNonEmpty(blk.Image.PublicPreviewURL, blk.Image.ImageURL)); u != "" {
					return u
				}
			}
		}
	}
	for _, m := range pv.Media {
		if u := x.SafePublicImageURL(firstNonEmpty(m.PublicPreviewURL, m.ImageURL)); u != "" {
			return u
		}
	}
	if pv.Card != nil {
		if u := x.SafePublicImageURL(pv.Card.CoverURL); u != "" {
			return u
		}
	}
	if pv.Retweeted != nil {
		if u := xPostPublicCoverURL(pv.Retweeted); u != "" {
			return u
		}
	}
	if pv.Quoted != nil {
		if u := xPostPublicCoverURL(pv.Quoted); u != "" {
			return u
		}
	}
	return ""
}

func xPostThumbCoverURL(pv *XPostDTO) string {
	if pv == nil {
		return ""
	}
	if pv.Article != nil {
		if pv.Article.Cover != nil {
			if u := firstNonEmpty(pv.Article.Cover.PublicPreviewURL, pv.Article.Cover.ImageURL); u != "" {
				return u
			}
		}
		for _, blk := range pv.Article.Blocks {
			if blk.Image != nil {
				if u := firstNonEmpty(blk.Image.PublicPreviewURL, blk.Image.ImageURL); u != "" {
					return u
				}
			}
		}
	}
	for _, m := range pv.Media {
		if u := firstNonEmpty(m.PublicPreviewURL, m.ImageURL); u != "" {
			return u
		}
	}
	if pv.Card != nil && pv.Card.CoverURL != "" {
		return pv.Card.CoverURL
	}
	if pv.Retweeted != nil {
		if u := xPostThumbCoverURL(pv.Retweeted); u != "" {
			return u
		}
	}
	if pv.Quoted != nil {
		if u := xPostThumbCoverURL(pv.Quoted); u != "" {
			return u
		}
	}
	return ""
}

func xPostDuration(pv *XPostDTO) int {
	if pv == nil {
		return 0
	}
	for _, m := range pv.Media {
		if m.DurationSec > 0 {
			return m.DurationSec
		}
	}
	if pv.Retweeted != nil {
		if d := xPostDuration(pv.Retweeted); d > 0 {
			return d
		}
	}
	if pv.Quoted != nil {
		if d := xPostDuration(pv.Quoted); d > 0 {
			return d
		}
	}
	return 0
}

func (b *Backend) resolveXForwarderHintName(hintUID, postAuthorUID, postAuthorName string) string {
	hintUID = strings.TrimSpace(hintUID)
	if hintUID == "" {
		return ""
	}
	if strings.TrimSpace(postAuthorUID) == hintUID && strings.TrimSpace(postAuthorName) != "" {
		return strings.TrimSpace(postAuthorName)
	}
	if b.subs != nil {
		if sub, acc, ok := b.subs.GetAccount(string(site.X), hintUID); ok {
			return firstNonEmpty(formatXDisplayName(acc.Name, acc.UniqueID), acc.Name, sub.Name)
		}
	}
	return ""
}

// DouyinLive queries a Douyin live room by web_rid and returns normalized room and anchor state.
func (b *Backend) DouyinLive(ctx context.Context, webRID string) (*DouyinLiveView, error) {
	if err := b.requireSiteLogin(site.Douyin); err != nil {
		return nil, err
	}
	detail, err := b.douyin.EnterLiveRoom(b.manualProbeContext(ctx), strings.TrimSpace(webRID), "")
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.Douyin, err)
		b.logError("DouyinLive", err)
		return nil, err
	}
	_ = b.finishManualSiteRequest(ctx, site.Douyin, nil)
	prefWebRID := detail.PreferredWebRID()
	if detail.OwnerSecUID != "" && prefWebRID != "" {
		b.syncDouyinAccountWebRID(detail.OwnerSecUID, prefWebRID)
	}
	if b.live != nil && detail.OwnerSecUID != "" {
		b.live.ObserveAccountLiveHint(site.Douyin, detail.OwnerSecUID, prefWebRID, detail.RoomID)
	}
	liveStatus := 0
	statusText := "未开播"
	if detail.RoomStatus == 2 {
		liveStatus = 1
		if detail.AudioOnly {
			statusText = "纯语音直播"
		} else {
			statusText = "直播中"
		}
	}
	acctState := &LiveAccountState{
		Site:         string(site.Douyin),
		AccountKey:   formatAccountKey(site.Douyin, detail.OwnerSecUID),
		RecordingKey: detail.LiveDedupeKey(),
		UID:          detail.OwnerSecUID,
		RoomID:       detail.RoomID,
		WebRID:       prefWebRID,
		Uname:        detail.OwnerNickname,
		Face:         detail.OwnerAvatar,
		Title:        detail.Title,
		Cover:        detail.CoverURL,
		AreaName:     detail.AreaName,
		LiveStatus:   liveStatus,
		LiveSince:    detail.LiveSince,
		StatusText:   statusText,
		Transport:    string(site.LiveTransportHTTPFLV),
		AudioOnly:    detail.AudioOnly,
	}
	if b.live != nil && detail.OwnerSecUID != "" {
		if cached, ok := b.live.CachedAccountState(site.Douyin, detail.OwnerSecUID); ok {
			if len(cached.Incidents) > 0 {
				acctState.Incidents = append([]library.LiveIncident(nil), cached.Incidents...)
			}
			if cached.Recording {
				acctState.Recording = true
				if cached.Transport != "" {
					acctState.Transport = cached.Transport
				}
				acctState.AudioOnly = acctState.AudioOnly || cached.AudioOnly
				acctState.RecordSession = cached.RecordSession
				acctState.RecordDurationSec = cached.RecordDurationSec
				acctState.RecordSpeedBps = cached.RecordSpeedBps
				acctState.RecordBytes = cached.RecordBytes
				acctState.RecordSegments = cached.RecordSegments
				acctState.RecordItemDir = cached.RecordItemDir
				acctState.RecordPartPath = firstNonEmpty(cached.RecordPartPath, resolveRecordingPartPath(cached.RecordItemDir))
				acctState.RecordPartIndex = cached.RecordPartIndex
				acctState.RecordPartBytes = cached.RecordPartBytes
				acctState.RecordPartReady = cached.RecordPartReady
				acctState.PreviewSupported = cached.PreviewSupported
				acctState.PreviewReason = cached.PreviewReason
			}
		}
	}
	canonicalURL := "https://live.douyin.com/" + prefWebRID
	return &DouyinLiveView{
		OwnerSecUID:  detail.OwnerSecUID,
		OwnerUID:     detail.OwnerUID,
		OwnerName:    detail.OwnerNickname,
		OwnerAvatar:  detail.OwnerAvatar,
		WebRID:       prefWebRID,
		RoomID:       detail.RoomID,
		LiveStatus:   liveStatus,
		StatusText:   statusText,
		Title:        detail.Title,
		CoverURL:     detail.CoverURL,
		AreaName:     detail.AreaName,
		LiveSince:    detail.LiveSince,
		AudioOnly:    detail.AudioOnly,
		CanonicalURL: canonicalURL,
		State:        acctState,
	}, nil
}

func (b *Backend) resolveWeiboForwarderHintName(hintUID, postAuthorUID, postAuthorName string) string {
	hintUID = strings.TrimSpace(hintUID)
	if hintUID == "" {
		return ""
	}
	if strings.TrimSpace(postAuthorUID) == hintUID && strings.TrimSpace(postAuthorName) != "" {
		return strings.TrimSpace(postAuthorName)
	}
	if b.subs != nil {
		if sub, acc, ok := b.subs.GetAccount(string(site.Weibo), hintUID); ok {
			return firstNonEmpty(acc.Name, sub.Name)
		}
	}
	return ""
}
