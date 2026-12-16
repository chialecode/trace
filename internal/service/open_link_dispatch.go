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
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/subscription"
)

// Resolve dispatches user input via site.Registry after enforcing per-site login gates with zero pre-auth network requests.
func (b *Backend) Resolve(ctx context.Context, rawInput string) (site.ResolveTarget, error) {
	if err := b.requireAnyLogin(); err != nil {
		return site.ResolveTarget{}, err
	}
	siteID, normalized, err := b.registry.DetectSite(rawInput)
	if err != nil {
		return site.ResolveTarget{}, err
	}
	if err := b.requireSiteLogin(siteID); err != nil {
		return site.ResolveTarget{}, err
	}
	res, ok := b.registry.Resolver(siteID)
	if !ok {
		return site.ResolveTarget{}, &site.Error{
			Site:        siteID,
			Kind:        site.ErrKindUnavailable,
			Unsupported: true,
			Message:     fmt.Sprintf("当前尚未启用 %s 站点解析器", siteID.DisplayName()),
		}
	}
	target, err := res.Resolve(ctx, normalized)
	if err != nil {
		return target, err
	}
	if target.Site == "" {
		target.Site = siteID
	}
	return target, nil
}

// OpenLink resolves user input across supported sites after enforcing per-site login gates,
// fetches detail metadata, records sanitized navigation history, and returns OpenLinkResult.
func (b *Backend) OpenLink(ctx context.Context, rawInput string) (*OpenLinkResult, error) {
	if err := b.requireAnyLogin(); err != nil {
		return nil, err
	}
	siteID, normalizedInput, err := b.registry.DetectSite(rawInput)
	if err != nil {
		return nil, err
	}
	if err := b.requireSiteLogin(siteID); err != nil {
		return nil, err
	}

	switch siteID {
	case site.Douyin:
		return b.openDouyinLink(ctx, normalizedInput)
	case site.Weibo:
		return b.openWeiboLink(ctx, normalizedInput)
	case site.X:
		return b.openXLink(ctx, normalizedInput)
	case site.Bilibili:
		// Continue below with Bilibili handler.
	default:
		return nil, &site.Error{
			Site:    siteID,
			Kind:    site.ErrKindBadRequest,
			Message: "不支持的站点标识: " + string(siteID),
		}
	}

	probeCtx := b.manualProbeContext(ctx)
	target, err := b.bili.ResolveLink(probeCtx, normalizedInput)
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.Bilibili, err)
		b.logError("OpenLink.Resolve", err)
		return nil, err
	}

	var roomStr string
	if target.RoomID > 0 {
		roomStr = strconv.FormatInt(target.RoomID, 10)
	}
	siteTarget := site.ResolveTarget{
		Site:          site.Bilibili,
		Kind:          target.Kind,
		ID:            target.ID,
		RoomID:        roomStr,
		NumericAID:    target.AID,
		Page:          target.Page,
		NumericRoomID: target.RoomID,
		NumericMid:    target.Mid,
		CanonicalURL:  target.CanonicalURL,
		Unsupported:   target.Unsupported,
		Reason:        target.Reason,
	}
	out := &OpenLinkResult{
		Site:       string(site.Bilibili),
		SiteTarget: &siteTarget,
		Target:     target,
	}

	switch target.Kind {
	case "video":
		vd, err := b.bili.VideoDetail(probeCtx, target.ID)
		if err != nil {
			err = b.finishManualSiteRequest(ctx, site.Bilibili, err)
			b.logError("OpenLink.VideoDetail", err)
			return nil, err
		}
		_ = b.finishManualSiteRequest(ctx, site.Bilibili, nil)
		out.Video = &vd
		if vd.Author.Mid > 0 && vd.Author.Face != "" {
			b.rememberAccountAvatar(string(site.Bilibili), strconv.FormatInt(vd.Author.Mid, 10), vd.Author.Face)
		}
		if item, ok, _ := b.lib.GetItem(vd.BVID); ok {
			out.CachedItem = &item
		}
		if err := b.lib.UpsertFeedEntry(library.FeedEntry{
			Site:         "bilibili",
			Kind:         "video",
			RawID:        vd.BVID,
			Mid:          vd.Author.Mid,
			AuthorName:   vd.Author.Name,
			AuthorFace:   vd.Author.Face,
			Title:        vd.Title,
			Summary:      vd.Desc,
			CoverURL:     vd.Cover,
			CanonicalURL: vd.CanonicalURL,
			PubTs:        vd.PubTs,
		}); err != nil {
			return nil, &bilibili.SiteError{Site: site.Bilibili, Kind: "storage", Message: "解析记录写入失败", Err: err}
		}
		out.HistoryThumbs = &HistoryThumbJob{Site: "bilibili", Kind: "video", ID: vd.BVID, AvatarURL: vd.Author.Face, CoverURL: vd.Cover}
		if err := b.history.Record(storage.HistoryEntry{
			Site:         "bilibili",
			Kind:         "video",
			ID:           vd.BVID,
			Title:        vd.Title,
			Subtitle:     vd.Author.Name,
			CanonicalURL: vd.CanonicalURL,
			DurationText: formatHistoryDuration(vd.Duration),
		}); err != nil {
			return nil, &bilibili.SiteError{Site: site.Bilibili, Kind: "storage", Message: "历史记录写入失败", Err: err}
		}

	case "user":
		space, err := b.bili.UserCard(probeCtx, target.Mid)
		if err != nil {
			err = b.finishManualSiteRequest(ctx, site.Bilibili, err)
			b.logError("OpenLink.UserCard", err)
			return nil, err
		}
		_ = b.finishManualSiteRequest(ctx, site.Bilibili, nil)
		out.User = &space
		if space.Mid > 0 && space.Face != "" {
			b.rememberAccountAvatar(string(site.Bilibili), strconv.FormatInt(space.Mid, 10), space.Face)
		}
		b.recordAccountWorks(site.Bilibili, strconv.FormatInt(space.Mid, 10), space.ArchiveCount)
		if dyns, dErr := b.bili.UserDynamics(probeCtx, target.Mid, ""); dErr == nil {
			out.UserDynamics = &dyns
		} else {
			dErr = b.finishManualSiteRequest(ctx, site.Bilibili, dErr)
			b.logError("OpenLink.UserDynamics", dErr)
			out.UserDynamicsError = dErr.Error()
		}
		userID := fmt.Sprintf("%d", space.Mid)
		out.HistoryThumbs = &HistoryThumbJob{Site: "bilibili", Kind: "user", ID: userID, AvatarURL: space.Face}
		if err := b.history.Record(storage.HistoryEntry{
			Site:         "bilibili",
			Kind:         "user",
			ID:           userID,
			Title:        space.Name,
			Subtitle:     space.Sign,
			CanonicalURL: space.CanonicalURL,
		}); err != nil {
			return nil, &bilibili.SiteError{Site: site.Bilibili, Kind: "storage", Message: "历史记录写入失败", Err: err}
		}

	case "dynamic":
		dyn, err := b.bili.DynamicDetail(probeCtx, target.ID)
		if err != nil {
			err = b.finishManualSiteRequest(ctx, site.Bilibili, err)
			b.logError("OpenLink.DynamicDetail", err)
			return nil, err
		}
		_ = b.finishManualSiteRequest(ctx, site.Bilibili, nil)
		out.Dynamic = &dyn
		if dyn.Author.Mid > 0 && dyn.Author.Face != "" {
			b.rememberAccountAvatar(string(site.Bilibili), strconv.FormatInt(dyn.Author.Mid, 10), dyn.Author.Face)
		}
		if dyn.Origin != nil && dyn.Origin.Author.Mid > 0 && dyn.Origin.Author.Face != "" {
			b.rememberAccountAvatar(string(site.Bilibili), strconv.FormatInt(dyn.Origin.Author.Mid, 10), dyn.Origin.Author.Face)
		}
		if item, ok, _ := b.lib.GetItem(library.CanonicalItemKey("bilibili", "dynamic", dyn.ID)); ok {
			out.CachedItem = &item
		}
		var coverURL string
		if len(dyn.Images) > 0 {
			coverURL = dyn.Images[0].URL
		} else if len(dyn.Videos) > 0 {
			coverURL = dyn.Videos[0].Cover
		}
		if err := b.lib.UpsertFeedEntry(library.FeedEntry{
			Site:         "bilibili",
			Kind:         "dynamic",
			RawID:        dyn.ID,
			Mid:          dyn.Author.Mid,
			AuthorName:   dyn.Author.Name,
			AuthorFace:   dyn.Author.Face,
			Title:        dyn.Title,
			Summary:      dyn.Text,
			CoverURL:     coverURL,
			CanonicalURL: dyn.CanonicalURL,
			PubTs:        dyn.PubTs,
		}); err != nil {
			return nil, &bilibili.SiteError{Site: site.Bilibili, Kind: "storage", Message: "解析记录写入失败", Err: err}
		}
		out.HistoryThumbs = &HistoryThumbJob{Site: "bilibili", Kind: "dynamic", ID: dyn.ID, AvatarURL: dyn.Author.Face, CoverURL: coverURL}
		if err := b.history.Record(storage.HistoryEntry{
			Site:         "bilibili",
			Kind:         "dynamic",
			ID:           dyn.ID,
			Title:        dyn.Title,
			Subtitle:     dyn.Author.Name,
			CanonicalURL: dyn.CanonicalURL,
		}); err != nil {
			return nil, &bilibili.SiteError{Site: site.Bilibili, Kind: "storage", Message: "历史记录写入失败", Err: err}
		}

	case "live":
		room, err := b.live.OpenRoom(probeCtx, target.RoomID)
		if err != nil {
			err = b.finishManualSiteRequest(ctx, site.Bilibili, err)
			b.logError("OpenLink.LiveRoom", err)
			return nil, err
		}
		out.LiveRoom = &room
		space, err := b.bili.UserCard(probeCtx, room.UID)
		if err != nil {
			err = b.finishManualSiteRequest(ctx, site.Bilibili, err)
			b.logError("OpenLink.LiveUserCard", err)
			return nil, err
		}
		_ = b.finishManualSiteRequest(ctx, site.Bilibili, nil)
		out.User = &space
		if space.Mid > 0 && space.Face != "" {
			b.rememberAccountAvatar(string(site.Bilibili), strconv.FormatInt(space.Mid, 10), space.Face)
		}
		b.recordAccountWorks(site.Bilibili, strconv.FormatInt(space.Mid, 10), space.ArchiveCount)
		if dyns, dErr := b.bili.UserDynamics(probeCtx, room.UID, ""); dErr == nil {
			out.UserDynamics = &dyns
		} else {
			dErr = b.finishManualSiteRequest(ctx, site.Bilibili, dErr)
			b.logError("OpenLink.LiveUserDynamics", dErr)
			out.UserDynamicsError = dErr.Error()
		}
		liveID := fmt.Sprintf("live:%d", room.RoomID)
		out.HistoryThumbs = &HistoryThumbJob{Site: "bilibili", Kind: "live", ID: liveID, AvatarURL: space.Face, CoverURL: room.Cover}
		if err := b.history.Record(storage.HistoryEntry{
			Site:         "bilibili",
			Kind:         "live",
			ID:           liveID,
			Title:        room.Title,
			Subtitle:     room.Uname,
			CanonicalURL: fmt.Sprintf("https://live.bilibili.com/%d", room.RoomID),
		}); err != nil {
			return nil, &bilibili.SiteError{Site: site.Bilibili, Kind: "storage", Message: "历史记录写入失败", Err: err}
		}
	}

	return out, nil
}

func (b *Backend) openDouyinLink(ctx context.Context, normalizedInput string) (*OpenLinkResult, error) {
	probeCtx := b.manualProbeContext(ctx)
	target, err := b.douyin.ResolveLink(probeCtx, normalizedInput)
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.Douyin, err)
		b.logError("OpenLink.DouyinResolve", err)
		return nil, err
	}
	out := &OpenLinkResult{
		Site:       string(site.Douyin),
		SiteTarget: &target,
		Target: bilibili.ResolveTarget{
			Kind:         target.Kind,
			ID:           target.ID,
			CanonicalURL: target.CanonicalURL,
			Unsupported:  target.Unsupported,
			Reason:       target.Reason,
		},
	}

	switch target.Kind {
	case "video", "note":
		wv, err := b.DouyinWork(ctx, target.ID)
		if err != nil {
			return nil, err
		}
		out.DouyinWork = wv
		out.CachedItem = wv.CachedItem
		feedKind := "video"
		histKind := "video"
		if wv.Kind == douyin.WorkKindNote {
			feedKind = "dynamic"
			histKind = "note"
		}
		out.Target.Kind = histKind
		out.SiteTarget.Kind = histKind
		if err := b.lib.UpsertFeedEntry(library.FeedEntry{
			Site:         "douyin",
			Kind:         feedKind,
			RawID:        wv.ID,
			AuthorUID:    wv.Author.SecUID,
			AuthorName:   wv.Author.Nickname,
			AuthorFace:   wv.Author.AvatarURL,
			Title:        wv.Title,
			Summary:      wv.Desc,
			CoverURL:     wv.CoverURL,
			CanonicalURL: wv.CanonicalURL,
			PubTs:        wv.CreateTime,
		}); err != nil {
			return nil, &site.Error{Site: site.Douyin, Kind: "storage", Message: "解析记录写入失败", Err: err}
		}
		out.HistoryThumbs = &HistoryThumbJob{
			Site:      "douyin",
			Kind:      histKind,
			ID:        wv.ID,
			AvatarURL: wv.Author.AvatarURL,
			CoverURL:  wv.CoverURL,
		}
		if err := b.history.Record(storage.HistoryEntry{
			Site:         "douyin",
			Kind:         histKind,
			ID:           wv.ID,
			Title:        wv.Title,
			Subtitle:     wv.Author.Nickname,
			CanonicalURL: wv.CanonicalURL,
			DurationText: formatHistoryDuration(wv.DurationSec),
		}); err != nil {
			return nil, &site.Error{Site: site.Douyin, Kind: "storage", Message: "历史记录写入失败", Err: err}
		}

	case "user":
		secUID := firstNonEmpty(target.SecUID, target.ID)
		uv, err := b.DouyinUser(ctx, secUID)
		if err != nil {
			return nil, err
		}
		out.DouyinUser = uv
		out.Target.ID = uv.SecUID
		out.SiteTarget.ID = uv.SecUID
		out.SiteTarget.SecUID = uv.SecUID
		out.DouyinUserWorks, out.DouyinUserWorksError = b.firstDouyinUserWorks(ctx, uv)
		out.HistoryThumbs = &HistoryThumbJob{
			Site:      "douyin",
			Kind:      "user",
			ID:        uv.SecUID,
			AvatarURL: uv.AvatarURL,
		}
		if err := b.history.Record(storage.HistoryEntry{
			Site:         "douyin",
			Kind:         "user",
			ID:           uv.SecUID,
			Title:        uv.Nickname,
			Subtitle:     uv.Signature,
			CanonicalURL: uv.CanonicalURL,
		}); err != nil {
			return nil, &site.Error{Site: site.Douyin, Kind: "storage", Message: "历史记录写入失败", Err: err}
		}

	case "live":
		webRID := firstNonEmpty(target.WebRID, target.ID)
		lv, err := b.DouyinLive(ctx, webRID)
		if err != nil {
			return nil, err
		}
		out.DouyinLive = lv
		if lv.OwnerSecUID != "" {
			if uv, uErr := b.DouyinUser(ctx, lv.OwnerSecUID); uErr == nil {
				if lv.State != nil {
					uv.LiveRoom = lv.State
					if lv.LiveStatus == 1 {
						uv.LiveStatus = 1
					}
				}
				out.DouyinUser = uv
				out.DouyinUserWorks, out.DouyinUserWorksError = b.firstDouyinUserWorks(ctx, uv)
			}
		}
		liveID := "live:" + lv.WebRID
		out.HistoryThumbs = &HistoryThumbJob{
			Site:      "douyin",
			Kind:      "live",
			ID:        liveID,
			AvatarURL: lv.OwnerAvatar,
			CoverURL:  lv.CoverURL,
		}
		if err := b.history.Record(storage.HistoryEntry{
			Site:         "douyin",
			Kind:         "live",
			ID:           liveID,
			Title:        firstNonEmpty(lv.Title, lv.OwnerName+"的直播间"),
			Subtitle:     lv.OwnerName,
			CanonicalURL: lv.CanonicalURL,
		}); err != nil {
			return nil, &site.Error{Site: site.Douyin, Kind: "storage", Message: "历史记录写入失败", Err: err}
		}
	}

	return out, nil
}

// firstDouyinUserWorks loads the first page of a user's works for the user
// page. A private account still shows its works to the followers it approved,
// which the signed-in account may be, so the works are always asked for: when
// they come back the page shows them (IsPrivate is cleared, PrivateVisible set);
// otherwise it says the account is private, without an error.
func (b *Backend) firstDouyinUserWorks(ctx context.Context, uv *DouyinUserView) (*DouyinUserWorksPage, string) {
	known := &douyin.UserProfile{
		SecUID:     uv.SecUID,
		AwemeCount: uv.AwemeCount,
		IsPrivate:  uv.IsPrivate,
	}
	wp, _, err := b.douyinUserWorks(ctx, uv.SecUID, "", known)
	if uv.IsPrivate {
		if err == nil && wp != nil && len(wp.Works) > 0 {
			uv.IsPrivate = false
			uv.PrivateVisible = true
			return wp, ""
		}
		// Only an empty list or a refusal means the works are not visible;
		// risk control, rate limits, an expired login or the network are
		// reported as they are, with a retry.
		if err == nil || site.IsKind(err, site.ErrKindForbidden) || site.IsKind(err, site.ErrKindUnavailable) {
			return nil, ""
		}
		return nil, err.Error()
	}
	if err != nil {
		return nil, err.Error()
	}
	return wp, ""
}

func (b *Backend) openWeiboLink(ctx context.Context, normalizedInput string) (*OpenLinkResult, error) {
	probeCtx := b.manualProbeContext(ctx)
	target, err := b.weibo.ResolveLink(probeCtx, normalizedInput)
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.Weibo, err)
		b.logError("OpenLink.WeiboResolve", err)
		return nil, err
	}
	out := &OpenLinkResult{
		Site:       string(site.Weibo),
		SiteTarget: &target,
		Target: bilibili.ResolveTarget{
			Kind:         target.Kind,
			ID:           target.ID,
			CanonicalURL: target.CanonicalURL,
			Unsupported:  target.Unsupported,
			Reason:       target.Reason,
		},
	}

	switch target.Kind {
	case "dynamic":
		hintUID := firstNonEmpty(target.HintAuthorUID, target.AuthorUID)
		pv, err := b.WeiboPost(ctx, target.ID)
		if err != nil {
			return nil, err
		}
		if hintUID != "" {
			pv.ForwarderHintUID = hintUID
			pv.ForwarderHintName = b.resolveWeiboForwarderHintName(hintUID, pv.Author.UID, pv.Author.ScreenName)
			out.SiteTarget.HintAuthorUID = hintUID
		}
		out.WeiboPost = pv
		out.CachedItem = pv.CachedItem
		out.Target.ID = pv.Mid
		out.SiteTarget.ID = pv.Mid
		out.SiteTarget.AuthorUID = pv.Author.UID
		out.SiteTarget.MblogID = pv.MblogID
		out.SiteTarget.CanonicalURL = pv.CanonicalURL
		title := weiboPostSummaryTitle(pv)
		if err := b.lib.UpsertFeedEntry(library.FeedEntry{
			Site:         string(site.Weibo),
			Kind:         "dynamic",
			RawID:        pv.Mid,
			AuthorUID:    pv.Author.UID,
			AuthorName:   pv.Author.ScreenName,
			AuthorFace:   weibo.SafePublicImageURL(pv.Author.AvatarURL),
			Title:        title,
			Summary:      pv.Text,
			CoverURL:     weiboPostPublicCoverURL(pv),
			CanonicalURL: pv.CanonicalURL,
			PubTs:        pv.CreatedAt,
		}); err != nil {
			return nil, &site.Error{Site: site.Weibo, Kind: "storage", Message: "解析记录写入失败", Err: err}
		}
		out.HistoryThumbs = &HistoryThumbJob{
			Site:      string(site.Weibo),
			Kind:      "dynamic",
			ID:        pv.Mid,
			AvatarURL: pv.Author.AvatarURL,
			CoverURL:  weiboPostThumbCoverURL(pv),
		}
		if err := b.history.Record(storage.HistoryEntry{
			Site:         string(site.Weibo),
			Kind:         "dynamic",
			ID:           pv.Mid,
			Title:        title,
			Subtitle:     pv.Author.ScreenName,
			CanonicalURL: pv.CanonicalURL,
			DurationText: formatHistoryDuration(weiboPostDuration(pv)),
		}); err != nil {
			return nil, &site.Error{Site: site.Weibo, Kind: "storage", Message: "历史记录写入失败", Err: err}
		}

	case "video":
		vv, err := b.WeiboVideo(ctx, target.ID)
		if err != nil {
			return nil, err
		}
		out.WeiboVideo = vv
		if vv.HostPost != nil {
			pv := vv.HostPost
			out.WeiboPost = pv
			out.CachedItem = pv.CachedItem
			out.Target.Kind = "dynamic"
			out.Target.ID = pv.Mid
			out.SiteTarget.Kind = "dynamic"
			out.SiteTarget.ID = pv.Mid
			out.SiteTarget.AuthorUID = pv.Author.UID
			out.SiteTarget.MblogID = pv.MblogID
			out.SiteTarget.CanonicalURL = pv.CanonicalURL
			title := weiboPostSummaryTitle(pv)
			if err := b.lib.UpsertFeedEntry(library.FeedEntry{
				Site:         string(site.Weibo),
				Kind:         "dynamic",
				RawID:        pv.Mid,
				AuthorUID:    pv.Author.UID,
				AuthorName:   pv.Author.ScreenName,
				AuthorFace:   weibo.SafePublicImageURL(pv.Author.AvatarURL),
				Title:        title,
				Summary:      pv.Text,
				CoverURL:     weiboPostPublicCoverURL(pv),
				CanonicalURL: pv.CanonicalURL,
				PubTs:        pv.CreatedAt,
			}); err != nil {
				return nil, &site.Error{Site: site.Weibo, Kind: "storage", Message: "解析记录写入失败", Err: err}
			}
			out.HistoryThumbs = &HistoryThumbJob{
				Site:      string(site.Weibo),
				Kind:      "dynamic",
				ID:        pv.Mid,
				AvatarURL: pv.Author.AvatarURL,
				CoverURL:  weiboPostThumbCoverURL(pv),
			}
			if err := b.history.Record(storage.HistoryEntry{
				Site:         string(site.Weibo),
				Kind:         "dynamic",
				ID:           pv.Mid,
				Title:        title,
				Subtitle:     pv.Author.ScreenName,
				CanonicalURL: pv.CanonicalURL,
				DurationText: formatHistoryDuration(weiboPostDuration(pv)),
			}); err != nil {
				return nil, &site.Error{Site: site.Weibo, Kind: "storage", Message: "历史记录写入失败", Err: err}
			}
		} else {
			out.CachedItem = vv.CachedItem
			rawID := strings.ReplaceAll(vv.ObjectID, ":", "_")
			title := firstNonEmpty(vv.Title, "微博视频 "+vv.ObjectID)
			if err := b.lib.UpsertFeedEntry(library.FeedEntry{
				Site:         string(site.Weibo),
				Kind:         "video",
				RawID:        rawID,
				AuthorUID:    vv.AuthorUID,
				AuthorName:   vv.AuthorName,
				Title:        title,
				CoverURL:     weiboVideoPublicCoverURL(vv.Video),
				CanonicalURL: vv.CanonicalURL,
			}); err != nil {
				return nil, &site.Error{Site: site.Weibo, Kind: "storage", Message: "解析记录写入失败", Err: err}
			}
			out.HistoryThumbs = &HistoryThumbJob{
				Site:     string(site.Weibo),
				Kind:     "video",
				ID:       rawID,
				CoverURL: weiboVideoThumbCoverURL(vv.Video),
			}
			if err := b.history.Record(storage.HistoryEntry{
				Site:         string(site.Weibo),
				Kind:         "video",
				ID:           rawID,
				Title:        title,
				Subtitle:     vv.AuthorName,
				CanonicalURL: vv.CanonicalURL,
				DurationText: formatHistoryDuration(weiboVideoDuration(vv.Video)),
			}); err != nil {
				return nil, &site.Error{Site: site.Weibo, Kind: "storage", Message: "历史记录写入失败", Err: err}
			}
		}

	case "user":
		uid := firstNonEmpty(target.AuthorUID, target.ID)
		uv, err := b.WeiboUser(ctx, uid)
		if err != nil {
			return nil, err
		}
		out.WeiboUser = uv
		out.Target.ID = uv.UID
		out.SiteTarget.ID = uv.UID
		out.SiteTarget.AuthorUID = uv.UID
		out.SiteTarget.CanonicalURL = uv.CanonicalURL
		known := &weibo.UserProfile{
			UID:           uv.UID,
			ScreenName:    uv.ScreenName,
			StatusesCount: uv.StatusesCount,
			BlockText:     uv.BlockText,
			IsMuteUser:    uv.IsMuteUser,
		}
		if postsPage, _, pErr := b.weiboUserPosts(ctx, uv.UID, "", weibo.FeatureAll, known); pErr == nil {
			out.WeiboUserPosts = postsPage
		} else {
			b.logError("OpenLink.WeiboUserPosts", pErr)
			if !(uv.IsMuteUser && site.IsKind(pErr, site.ErrKindUnavailable)) {
				out.WeiboUserPostsError = pErr.Error()
			}
		}
		out.HistoryThumbs = &HistoryThumbJob{
			Site:      string(site.Weibo),
			Kind:      "user",
			ID:        uv.UID,
			AvatarURL: uv.AvatarURL,
		}
		if err := b.history.Record(storage.HistoryEntry{
			Site:         string(site.Weibo),
			Kind:         "user",
			ID:           uv.UID,
			Title:        uv.ScreenName,
			Subtitle:     uv.Description,
			CanonicalURL: uv.CanonicalURL,
		}); err != nil {
			return nil, &site.Error{Site: site.Weibo, Kind: "storage", Message: "历史记录写入失败", Err: err}
		}

	case "live":
		return nil, &site.Error{
			Site:        site.Weibo,
			Kind:        site.ErrKindUnsupportedLink,
			Unsupported: true,
			Message:     "微博直播暂不支持录制，可以在浏览器中打开",
		}

	default:
		return nil, &site.Error{
			Site:        site.Weibo,
			Kind:        site.ErrKindUnsupportedLink,
			Unsupported: true,
			Message:     firstNonEmpty(target.Reason, "暂不支持这种微博链接"),
		}
	}

	return out, nil
}

func (b *Backend) openXLink(ctx context.Context, normalizedInput string) (*OpenLinkResult, error) {
	probeCtx := b.xProfileProbeContext(ctx)
	target, err := b.x.ResolveLink(probeCtx, normalizedInput)
	if err != nil {
		err = b.finishManualSiteRequest(ctx, site.X, err)
		b.logError("OpenLink.XResolve", err)
		return nil, err
	}
	out := &OpenLinkResult{
		Site:       string(site.X),
		SiteTarget: &target,
		Target: bilibili.ResolveTarget{
			Kind:         target.Kind,
			ID:           target.ID,
			CanonicalURL: target.CanonicalURL,
			Unsupported:  target.Unsupported,
			Reason:       target.Reason,
		},
	}

	switch target.Kind {
	case "dynamic":
		pv, err := b.XPost(ctx, target.ID)
		if err != nil {
			return nil, err
		}
		out.XPost = pv
		out.CachedItem = pv.CachedItem
		out.Target.ID = pv.ID
		out.SiteTarget.ID = pv.ID
		out.SiteTarget.AuthorUID = pv.Author.RestID
		out.SiteTarget.CanonicalURL = pv.CanonicalURL
		title := xPostSummaryTitle(pv)
		authorName := xPostAuthorDisplayName(pv.Author)
		if err := b.lib.UpsertFeedEntry(library.FeedEntry{
			Site:         string(site.X),
			Kind:         "dynamic",
			RawID:        pv.ID,
			AuthorUID:    pv.Author.RestID,
			AuthorName:   authorName,
			AuthorFace:   x.SafePublicImageURL(pv.Author.AvatarURL),
			Title:        title,
			Summary:      pv.Text,
			CoverURL:     xPostPublicCoverURL(pv),
			CanonicalURL: pv.CanonicalURL,
			PubTs:        pv.CreatedAt,
		}); err != nil {
			return nil, &site.Error{Site: site.X, Kind: "storage", Message: "解析记录写入失败", Err: err}
		}
		out.HistoryThumbs = &HistoryThumbJob{
			Site:      string(site.X),
			Kind:      "dynamic",
			ID:        pv.ID,
			AvatarURL: pv.Author.AvatarURL,
			CoverURL:  xPostThumbCoverURL(pv),
		}
		if err := b.history.Record(storage.HistoryEntry{
			Site:         string(site.X),
			Kind:         "dynamic",
			ID:           pv.ID,
			Title:        title,
			Subtitle:     authorName,
			CanonicalURL: pv.CanonicalURL,
			DurationText: formatHistoryDuration(xPostDuration(pv)),
		}); err != nil {
			return nil, &site.Error{Site: site.X, Kind: "storage", Message: "历史记录写入失败", Err: err}
		}

	case "user":
		uid := firstNonEmpty(target.AuthorUID, target.ID)
		uv, err := b.XUser(ctx, uid)
		if err != nil {
			return nil, err
		}
		initialTab, ok := x.NormalizeProfileTab(target.Tab)
		if !ok {
			initialTab = x.ProfileTabPosts
		}
		out.XUser = uv
		out.XUserTab = initialTab
		out.Target.ID = uv.RestID
		out.SiteTarget.ID = uv.RestID
		out.SiteTarget.AuthorUID = uv.RestID
		out.SiteTarget.Tab = target.Tab
		out.SiteTarget.CanonicalURL = uv.CanonicalURL
		known := &x.UserProfile{
			RestID:        uv.RestID,
			ScreenName:    uv.ScreenName,
			Name:          uv.Name,
			StatusesCount: uv.StatusesCount,
			MediaCount:    uv.MediaCount,
			Protected:     uv.Protected,
		}
		if postsPage, _, pErr := b.xUserTabPosts(ctx, uv.RestID, initialTab, "", known); pErr == nil {
			out.XUserPosts = postsPage
		} else {
			b.logError("OpenLink.XUserPosts", pErr)
			out.XUserPostsError = pErr.Error()
		}
		if strings.EqualFold(strings.TrimSpace(target.Tab), "lists") {
			if listsPage, lErr := b.XUserLists(ctx, uv.RestID); lErr == nil {
				out.XUserLists = listsPage
			} else {
				b.logError("OpenLink.XUserLists", lErr)
				out.XUserListsError = lErr.Error()
			}
		}
		out.HistoryThumbs = &HistoryThumbJob{
			Site:      string(site.X),
			Kind:      "user",
			ID:        uv.RestID,
			AvatarURL: uv.AvatarURL,
		}
		if err := b.history.Record(storage.HistoryEntry{
			Site:         string(site.X),
			Kind:         "user",
			ID:           uv.RestID,
			Title:        formatXDisplayName(uv.Name, uv.ScreenName),
			Subtitle:     uv.Description,
			CanonicalURL: uv.CanonicalURL,
		}); err != nil {
			return nil, &site.Error{Site: site.X, Kind: "storage", Message: "历史记录写入失败", Err: err}
		}

	case "x_list":
		lv, err := b.OpenXList(ctx, target.ID)
		if err != nil {
			return nil, err
		}
		listTab := strings.ToLower(strings.TrimSpace(target.Tab))
		if listTab != "members" {
			listTab = "posts"
		}
		out.XList = lv
		out.XListTab = listTab
		out.Target.ID = lv.ID
		out.SiteTarget.ID = lv.ID
		out.SiteTarget.CanonicalURL = lv.CanonicalURL
		if tweetsPage, tErr := b.XListTweets(ctx, lv.ID, ""); tErr == nil {
			out.XListTweets = tweetsPage
		} else {
			b.logError("OpenLink.XListTweets", tErr)
			out.XListTweetsError = tErr.Error()
		}
		out.HistoryThumbs = &HistoryThumbJob{
			Site:      string(site.X),
			Kind:      "x_list",
			ID:        lv.ID,
			AvatarURL: lv.Creator.AvatarURL,
			CoverURL:  lv.BannerURL,
		}
		if err := b.history.Record(storage.HistoryEntry{
			Site:         string(site.X),
			Kind:         "x_list",
			ID:           lv.ID,
			Title:        firstNonEmpty(lv.Name, "X 列表 "+lv.ID),
			Subtitle:     formatXListHistorySubtitle(lv),
			CanonicalURL: lv.CanonicalURL,
		}); err != nil {
			return nil, &site.Error{Site: site.X, Kind: "storage", Message: "历史记录写入失败", Err: err}
		}

	case "live":
		return nil, &site.Error{
			Site:        site.X,
			Kind:        site.ErrKindUnsupportedLink,
			Unsupported: true,
			Message:     x.LiveUnsupportedText,
		}

	default:
		return nil, &site.Error{
			Site:        site.X,
			Kind:        site.ErrKindUnsupportedLink,
			Unsupported: true,
			Message:     firstNonEmpty(target.Reason, "暂不支持这种 X 链接"),
		}
	}

	return out, nil
}

// OpenExternalLink validates rawURL strictly as an HTTP/HTTPS URL without
// credentials or control characters and opens it via the Desktop shell adapter
// (recorded in memory without launching external processes under MockDesktop / TRACE_QUIET).
func (b *Backend) OpenExternalLink(rawURL string) error {
	clean, err := subscription.ValidateCustomLinkURL(rawURL)
	if err != nil {
		return err
	}
	if b.desktop == nil {
		return fmt.Errorf("desktop handler unavailable")
	}
	return b.desktop.OpenExternalURL(clean)
}
