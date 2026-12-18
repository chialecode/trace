package service

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
)

type queuePartEnqueuer func(ctx context.Context) ([]string, error)

type queueEnqueued struct {
	taskIDs        []string
	itemKey        string
	title          string
	nextParts      []queuePartEnqueuer
	pendingPages   []int
	probedNoTask   bool
	probeRejected  bool
	reusedListPlan bool
}

// queueCandidate is one post from a creator's user page list that the background
// cache queue may inspect, skip, or enqueue into the download manager.
type queueCandidate struct {
	key           string
	title         string
	uncacheable   bool
	inspectCached func(meta library.ItemMetadata, queueOrigin string) cachedInspectDecision
	enqueue       func(ctx context.Context) (queueEnqueued, error)
}

type queuePager func(ctx context.Context, cursor string) (items []queueCandidate, nextCursor string, hasMore bool, err error)

type queueStepMeta struct {
	completionNote string
}

type queueStepMetaKey struct{}

func withQueueStepMeta(ctx context.Context) (context.Context, *queueStepMeta) {
	meta := &queueStepMeta{}
	return context.WithValue(ctx, queueStepMetaKey{}, meta), meta
}

func setQueueStepCompletionNote(ctx context.Context, note string) {
	if meta, ok := ctx.Value(queueStepMetaKey{}).(*queueStepMeta); ok && meta != nil {
		meta.completionNote = strings.TrimSpace(note)
	}
}

func normalizeCacheQueueTarget(rawSite, rawList, rawUser string) (site.ID, string, string, error) {
	siteID, err := normalizeSiteID(rawSite)
	if err != nil {
		return "", "", "", err
	}
	list := strings.ToLower(strings.TrimSpace(rawList))
	switch siteID {
	case site.Bilibili:
		if list == "" {
			list = "dynamics"
		}
		if list == CacheQueueListSiteBackfill {
			return site.Bilibili, CacheQueueListSiteBackfill, CacheQueueBackfillUser, nil
		}
		if list == CacheQueueListQualityRecheck {
			return site.Bilibili, CacheQueueListQualityRecheck, CacheQueueRecheckUser, nil
		}
		if list != "dynamics" && list != "videos" {
			return "", "", "", &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "不支持的哔哩哔哩列表类型"}
		}
		mid, perr := strconv.ParseInt(strings.TrimSpace(rawUser), 10, 64)
		if perr != nil || mid <= 0 {
			return "", "", "", &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "用户 UID 无效"}
		}
		return site.Bilibili, list, strconv.FormatInt(mid, 10), nil

	case site.Douyin:
		if list == "" {
			list = "works"
		}
		if list == CacheQueueListSiteBackfill {
			return site.Douyin, CacheQueueListSiteBackfill, CacheQueueBackfillUser, nil
		}
		if list == CacheQueueListQualityRecheck {
			return site.Douyin, CacheQueueListQualityRecheck, CacheQueueRecheckUser, nil
		}
		if list != "works" {
			return "", "", "", &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "不支持的抖音列表类型"}
		}
		secUID := strings.TrimSpace(rawUser)
		if secUID == "" || strings.ContainsAny(secUID, " \t\r\n?=&;/\\:") {
			return "", "", "", &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "抖音用户无效"}
		}
		return site.Douyin, "works", secUID, nil

	case site.Weibo:
		if list == "" {
			list = "posts"
		}
		if list == CacheQueueListWeiboBackfill {
			return site.Weibo, CacheQueueListWeiboBackfill, CacheQueueBackfillUser, nil
		}
		if list == CacheQueueListQualityRecheck {
			return site.Weibo, CacheQueueListQualityRecheck, CacheQueueRecheckUser, nil
		}
		if list != "posts" {
			return "", "", "", &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "不支持的微博列表类型"}
		}
		normUID, uerr := site.NormalizeUID(site.Weibo, rawUser)
		if uerr != nil {
			return "", "", "", &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "微博用户 UID 无效"}
		}
		return site.Weibo, "posts", normUID, nil

	case site.X:
		if list == "" {
			list = "posts"
		}
		if list == CacheQueueListSiteBackfill {
			return site.X, CacheQueueListSiteBackfill, CacheQueueBackfillUser, nil
		}
		if list == CacheQueueListQualityRecheck {
			return site.X, CacheQueueListQualityRecheck, CacheQueueRecheckUser, nil
		}
		if list == CacheQueueListXSearchBackfill {
			normUID, uerr := site.NormalizeUID(site.X, rawUser)
			if uerr != nil {
				return "", "", "", &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "X 用户 rest_id 无效"}
			}
			return site.X, CacheQueueListXSearchBackfill, normUID, nil
		}
		if list != "posts" {
			return "", "", "", &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "不支持的 X 列表类型"}
		}
		normUID, uerr := site.NormalizeUID(site.X, rawUser)
		if uerr != nil {
			return "", "", "", &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "X 用户 rest_id 无效"}
		}
		return site.X, "posts", normUID, nil

	default:
		return "", "", "", &site.Error{Kind: site.ErrKindBadRequest, Message: "不支持的站点"}
	}
}

func cacheQueueListLabel(siteID, list string) string {
	cleanList := strings.ToLower(strings.TrimSpace(list))
	if cleanList == CacheQueueListWeiboBackfill || cleanList == CacheQueueListSiteBackfill {
		return "历史缓存补全"
	}
	if cleanList == CacheQueueListQualityRecheck {
		return "画质延迟复查"
	}
	if cleanList == CacheQueueListXSearchBackfill {
		return "搜索补全更早帖子"
	}
	switch strings.ToLower(strings.TrimSpace(siteID)) {
	case string(site.Douyin):
		return "作品"
	case string(site.Weibo):
		return "微博"
	case string(site.X):
		return "帖子"
	default:
		if cleanList == "videos" {
			return "投稿"
		}
		return "动态"
	}
}

func (b *Backend) buildQueueLoadedAndPager(siteID site.ID, list, normUser string, req CacheQueueRequest) ([]queueCandidate, queuePager, bool, error) {
	pager, err := b.buildQueuePager(siteID, list, normUser, req.UserName)
	if err != nil {
		return nil, nil, false, err
	}
	var loaded []queueCandidate
	fallbackRefetch := false
	switch {
	case siteID == site.Bilibili && list == "videos":
		for _, v := range req.Videos {
			loaded = append(loaded, b.videoItemQueueCandidate(v, queueForMid(normUser)))
		}
	case siteID == site.Bilibili:
		for i := range req.Dynamics {
			loaded = append(loaded, b.dynamicQueueCandidate(req.Dynamics[i]))
		}
	case siteID == site.Douyin:
		for _, w := range req.Works {
			cand, hit := b.workQueueCandidateWithHit(w, normUser, req.UserName)
			if !hit {
				fallbackRefetch = true
				break
			}
			loaded = append(loaded, cand)
		}
	case siteID == site.Weibo:
		if len(req.WeiboPosts) > 0 {
			hitCount := 0
			for _, p := range req.WeiboPosts {
				cand, hit := b.weiboPostViewQueueCandidateWithHit(p)
				if hit {
					hitCount++
				}
				loaded = append(loaded, cand)
			}
			// Only discard page 1 and refetch mymblog when ZERO items hit the in-memory
			// plan cache (e.g. entire snapshot expired). When some items hit cache, retain
			// all cache hits and handle only individual misses via inspectProbePaced / EnrichLongText.
			if hitCount == 0 {
				fallbackRefetch = true
			}
		}
	case siteID == site.X:
		for _, p := range req.XPosts {
			cand, hit := b.xPostDTOQueueCandidateWithHit(p)
			if !hit {
				fallbackRefetch = true
				break
			}
			loaded = append(loaded, cand)
		}
	}
	if fallbackRefetch {
		// DEC-096: Never degrade first-page loaded items to inspectCached=nil when
		// DTOs miss the in-memory plan cache (15min TTL, 512 LRU, setting change,
		// or unstitched article/thread); discard the stale snapshot so page 1 refetches fresh.
		return nil, pager, true, nil
	}
	return loaded, pager, false, nil
}

// normalizeQueueInitialCursor guards against passing an incompatible feature=0
// UI cursor (e.g. "2:<since_id>") into a feature=1 Weibo full-cache pager when
// FullCacheUseFeatureOriginal is explicitly enabled. Retained UI Page 1 items
// stay buffered and are deduplicated via seenKeys while API pagination restarts
// cleanly at page=1 ("1:") so no originals between UI Page 1 and API Page 2 are dropped.
func (b *Backend) normalizeQueueInitialCursor(normSite site.ID, loaded []queueCandidate, req *CacheQueueRequest) {
	if normSite != site.Weibo || !b.weiboFullCacheUseFeatureOriginal() || req == nil {
		return
	}
	if len(loaded) > 0 {
		if req.HasMore {
			req.Cursor = "1:"
		} else {
			req.Cursor = ""
		}
		return
	}
	if strings.TrimSpace(req.Cursor) != "" {
		req.Cursor = ""
	}
}

// buildQueuePager pages the queue's list; userName is the account's name,
// recorded on co-creations cached for them.
func (b *Backend) buildQueuePager(siteID site.ID, list, normUser, userName string) (queuePager, error) {
	switch {
	case siteID == site.Bilibili && list == "videos":
		mid, err := strconv.ParseInt(normUser, 10, 64)
		if err != nil || mid <= 0 {
			return nil, &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "用户 UID 无效"}
		}
		return func(ctx context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			page, _ := strconv.Atoi(cursor)
			if page < 1 {
				page = 1
			}
			res, err := b.bili.UserVideos(ctx, mid, page, 30, "pubdate", "")
			if err != nil {
				return nil, "", false, err
			}
			if page == 1 {
				b.recordAccountWorks(site.Bilibili, strconv.FormatInt(mid, 10), res.Total)
			}
			out := make([]queueCandidate, 0, len(res.Items))
			for _, v := range res.Items {
				out = append(out, b.videoItemQueueCandidate(v, mid))
			}
			hasMore := page*max(res.PageSize, 1) < res.Total && len(res.Items) > 0
			return out, strconv.Itoa(page + 1), hasMore, nil
		}, nil

	case siteID == site.Bilibili:
		mid, err := strconv.ParseInt(normUser, 10, 64)
		if err != nil || mid <= 0 {
			return nil, &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "用户 UID 无效"}
		}
		return func(ctx context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			cleanCursor := strings.TrimSpace(cursor)
			res, err := b.bili.UserDynamics(ctx, mid, cleanCursor)
			if err != nil {
				return nil, "", false, err
			}
			out := make([]queueCandidate, 0, len(res.Items))
			for i := range res.Items {
				out = append(out, b.dynamicQueueCandidate(res.Items[i]))
			}
			nextOffset := strings.TrimSpace(res.Offset)
			hasMore := res.HasMore && nextOffset != "" && nextOffset != cleanCursor
			return out, nextOffset, hasMore, nil
		}, nil

	case siteID == site.Douyin:
		secUID := strings.TrimSpace(normUser)
		if secUID == "" {
			return nil, &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "抖音用户无效"}
		}
		consecutiveEmptyFollowups := 0
		return func(ctx context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			cleanCursor := strings.TrimSpace(cursor)
			res, details, err := b.douyinUserWorks(ctx, secUID, cleanCursor, nil)
			if err != nil {
				return nil, "", false, err
			}
			// douyin.md §9.2 row 4 (matching douyin/adapter.go): allow at most 1 consecutive
			// empty filtered page when has_more == 1 and max_cursor advances; escalate to
			// ErrKindRiskControl on a 2nd consecutive empty page or stalled cursor.
			if len(details) == 0 && res.EmptyFollowupSuggested {
				nextCur := strings.TrimSpace(res.NextCursor)
				if consecutiveEmptyFollowups == 0 && res.HasMore && nextCur != "" && nextCur != "0" && nextCur != cleanCursor {
					consecutiveEmptyFollowups = 1
					return nil, nextCur, true, nil
				}
				return nil, "", false, &site.Error{
					Site:    site.Douyin,
					Kind:    site.ErrKindRiskControl,
					Message: "抖音连续两页返回空作品列表，已中止翻页",
				}
			}
			if res.UncertainEmpty {
				return nil, "", false, &site.Error{
					Site:    site.Douyin,
					Kind:    site.ErrKindRiskControl,
					Message: firstNonEmpty(res.UncertainReason, "抖音返回空作品列表，可能被拦截或登录已失效"),
				}
			}
			if len(details) == 0 && consecutiveEmptyFollowups > 0 {
				return nil, "", false, &site.Error{
					Site:    site.Douyin,
					Kind:    site.ErrKindRiskControl,
					Message: "抖音连续两页返回空作品列表，已中止翻页",
				}
			}
			consecutiveEmptyFollowups = 0
			out := make([]queueCandidate, 0, len(details))
			for i := range details {
				out = append(out, b.douyinDetailQueueCandidate(details[i], secUID, userName))
			}
			nextCur := strings.TrimSpace(res.NextCursor)
			return out, nextCur, res.HasMore && nextCur != "" && nextCur != cleanCursor, nil
		}, nil

	case siteID == site.Weibo:
		uid, uerr := site.NormalizeUID(site.Weibo, normUser)
		if uerr != nil {
			return nil, &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "微博用户 UID 无效"}
		}
		return func(ctx context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			feature := weibo.FeatureAll
			if b.weiboFullCacheUseFeatureOriginal() {
				feature = weibo.FeatureOriginal
			}
			pageNum, sinceID := weibo.ParseCursor(cursor)
			page, err := b.weibo.GetUserPosts(ctx, weibo.UserPostsRequest{
				UID:               uid,
				Page:              pageNum,
				SinceID:           sinceID,
				Feature:           feature,
				CrossCheckProfile: pageNum == 1,
				StreamOptions: weibo.StreamSelectOptions{
					PreferredCodec: b.preferredWeiboCodec(),
					MaxResolution:  b.currentWeiboMaxResolution(),
				},
			})
			if err != nil {
				return nil, "", false, err
			}
			if pageNum == 1 {
				if page.Author != nil && page.Author.StatusesCount > 0 {
					b.recordAccountWorks(site.Weibo, uid, page.Author.StatusesCount)
				} else if page.Total > 0 {
					b.recordAccountWorks(site.Weibo, uid, page.Total)
				}
			}
			if page.UncertainEmpty {
				// DEC-089: page-1 empty timeline on a single Weibo account must never escalate
				// to site-wide risk_control backoff; stop only this account's queue cleanly.
				return nil, "", false, &site.Error{
					Site:    site.Weibo,
					Kind:    site.ErrKindUnavailable,
					Message: firstNonEmpty(page.UncertainReason, "第 1 页暂无可见微博（可能为全私密、超出可见时间窗或账号受限），已停止该账号队列，不影响其他账号"),
				}
			}
			nextCursor := ""
			hasMore := page.HasMore && !page.BottomTipsVisible
			if hasMore {
				nextCursor = weibo.FormatCursor(page.NextPage, page.NextSinceID)
				if nextCursor == "" {
					hasMore = false
				}
			}
			if page.BottomTipsVisible || (!hasMore && strings.TrimSpace(page.BottomTipsText) != "") {
				setQueueStepCompletionNote(ctx, firstNonEmpty(page.BottomTipsText, "已到达博主设置的可见范围"))
			}
			out := make([]queueCandidate, 0, len(page.Posts))
			for i := range page.Posts {
				out = append(out, b.weiboPostQueueCandidate(page.Posts[i]))
			}
			return out, nextCursor, hasMore, nil
		}, nil

	case siteID == site.X && list == CacheQueueListXSearchBackfill:
		uid, uerr := site.NormalizeUID(site.X, normUser)
		if uerr != nil {
			return nil, &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "X 用户 rest_id 无效"}
		}
		return b.buildXSearchBackfillPager(uid), nil

	case siteID == site.X:
		uid, uerr := site.NormalizeUID(site.X, normUser)
		if uerr != nil {
			return nil, &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "X 用户 rest_id 无效"}
		}
		totalFetched := 0
		seenIDs := make(map[string]bool)
		return func(ctx context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			cleanCursor := strings.TrimSpace(cursor)
			page, err := b.x.GetUserTweets(ctx, x.UserTweetsRequest{
				RestID:            uid,
				Cursor:            cleanCursor,
				SeenIDs:           seenIDs,
				CrossCheckProfile: cleanCursor == "",
				TotalFetched:      totalFetched,
			})
			if err != nil {
				return nil, "", false, err
			}
			totalFetched += len(page.Posts)
			if cleanCursor == "" && page.Author != nil && page.Author.StatusesCount > 0 {
				b.recordAccountWorks(site.X, uid, page.Author.StatusesCount)
			}
			if page.UncertainEmpty {
				return nil, "", false, &site.Error{
					Site:    site.X,
					Kind:    site.ErrKindRiskControl,
					Message: firstNonEmpty(page.UncertainReason, "X 返回空列表，可能被拦截或登录已失效"),
				}
			}
			if page.ReachedVisibleLimit || page.BottomTipsVisible {
				setQueueStepCompletionNote(ctx, firstNonEmpty(page.BottomTipsText, x.VisibleTimelineLimitText))
			}
			out := make([]queueCandidate, 0, len(page.Posts))
			for i := range page.Posts {
				out = append(out, b.xPostQueueCandidate(page.Posts[i]))
			}
			nextCursor := ""
			hasMore := page.HasMore && !page.ReachedVisibleLimit && !page.BottomTipsVisible
			if hasMore {
				nextCursor = strings.TrimSpace(page.NextCursor)
				if nextCursor == "" {
					hasMore = false
				}
			}
			return out, nextCursor, hasMore, nil
		}, nil

	default:
		return nil, &site.Error{Kind: site.ErrKindBadRequest, Message: "不支持的站点"}
	}
}

func queueForMid(normUser string) int64 {
	mid, err := strconv.ParseInt(strings.TrimSpace(normUser), 10, 64)
	if err != nil || mid <= 0 {
		return 0
	}
	return mid
}

// videoQueueCandidate enqueues one 投稿 video for the queue's creator forMid;
// a collaboration video they are a member of is stored under their folder
// (DEC-056).
func (b *Backend) videoQueueCandidate(bvid, fallbackTitle string, forMid int64) queueCandidate {
	return b.videoItemQueueCandidate(bilibili.UserVideoItem{
		BVID:  bvid,
		Title: fallbackTitle,
	}, forMid)
}

func (b *Backend) videoItemQueueCandidate(v bilibili.UserVideoItem, forMid int64) queueCandidate {
	itemCopy := v
	cleanID := strings.TrimSpace(itemCopy.BVID)
	fallbackTitle := itemCopy.Title
	var itemKey string
	if cleanID != "" {
		itemKey = library.CanonicalItemKey("bilibili", "video", cleanID)
	}
	return queueCandidate{
		key:   itemKey,
		title: trimQueueSummaryTitle(fallbackTitle),
		inspectCached: func(meta library.ItemMetadata, queueOrigin string) cachedInspectDecision {
			return b.inspectBilibiliCachedVideo(itemCopy, meta, queueOrigin, forMid)
		},
		enqueue: func(ctx context.Context) (queueEnqueued, error) {
			vd, err := b.bili.VideoDetail(ctx, cleanID)
			if err != nil {
				return queueEnqueued{}, err
			}
			if vd.IsUpowerLocked() {
				b.logInfo("cache_queue skip upower-locked video key=" + itemKey)
				return queueEnqueued{
					itemKey:      itemKey,
					title:        trimQueueSummaryTitle(firstNonEmpty(vd.Title, fallbackTitle, cleanID)),
					probedNoTask: true,
				}, nil
			}
			if len(vd.Pages) == 0 {
				return queueEnqueued{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "视频无可用分P"}
			}
			detailCopy := vd
			firstPage := vd.Pages[0].Page
			tasks, err := b.EnqueueVideoCache(ctx, download.VideoEnqueueRequest{
				BVID:   cleanID,
				Detail: &detailCopy,
				Pages:  []int{firstPage},
				Source: "queue",
				ForMid: forMid,
			})
			if err != nil {
				return queueEnqueued{}, err
			}
			var ids []string
			for _, t := range tasks {
				ids = append(ids, t.TaskID)
			}
			var nextParts []queuePartEnqueuer
			var pendingPages []int
			if len(vd.Pages) > 1 {
				for _, vp := range vd.Pages[1:] {
					pageNum := vp.Page
					pendingPages = append(pendingPages, pageNum)
					nextParts = append(nextParts, b.makeBilibiliPartEnqueuer(cleanID, &detailCopy, pageNum, forMid))
				}
			}
			title := firstNonEmpty(vd.Title, fallbackTitle, cleanID)
			return queueEnqueued{
				taskIDs:      ids,
				itemKey:      itemKey,
				title:        trimQueueSummaryTitle(title),
				nextParts:    nextParts,
				pendingPages: pendingPages,
			}, nil
		},
	}
}

func (b *Backend) makeBilibiliPartEnqueuer(bvid string, detail *bilibili.VideoDetail, pageNum int, forMid int64) queuePartEnqueuer {
	return func(partCtx context.Context) ([]string, error) {
		ptasks, perr := b.EnqueueVideoCache(partCtx, download.VideoEnqueueRequest{
			BVID:   bvid,
			Detail: detail,
			Pages:  []int{pageNum},
			Source: "queue",
			ForMid: forMid,
		})
		if perr != nil {
			return nil, perr
		}
		pids := make([]string, 0, len(ptasks))
		for _, pt := range ptasks {
			pids = append(pids, pt.TaskID)
		}
		return pids, nil
	}
}

func (b *Backend) buildBilibiliPartEnqueuers(bvid string, pages []int, forMid int64) []queuePartEnqueuer {
	bvid = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(bvid), "bilibili:video:"))
	if bvid == "" || len(pages) == 0 {
		return nil
	}
	out := make([]queuePartEnqueuer, 0, len(pages))
	for _, p := range pages {
		if p > 0 {
			out = append(out, b.makeBilibiliPartEnqueuer(bvid, nil, p, forMid))
		}
	}
	return out
}

func (b *Backend) dynamicQueueCandidate(d bilibili.DynamicItem) queueCandidate {
	item := d
	cleanID := strings.TrimSpace(d.ID)
	var itemKey string
	if cleanID != "" {
		itemKey = library.CanonicalItemKey("bilibili", "dynamic", cleanID)
	}
	title := trimQueueSummaryTitle(firstNonEmpty(d.Title, d.Text, cleanID))
	isLiveRcmd := strings.EqualFold(strings.TrimSpace(d.Type), "DYNAMIC_TYPE_LIVE_RCMD")
	uncacheable := isLiveRcmd || d.Blocked
	var inspectFn func(meta library.ItemMetadata, queueOrigin string) cachedInspectDecision
	if !uncacheable {
		inspectFn = func(meta library.ItemMetadata, queueOrigin string) cachedInspectDecision {
			return b.inspectBilibiliCachedDynamicDeferred(item, meta, queueOrigin)
		}
	}
	return queueCandidate{
		key:           itemKey,
		title:         title,
		uncacheable:   uncacheable,
		inspectCached: inspectFn,
		enqueue: func(ctx context.Context) (queueEnqueued, error) {
			t, err := b.EnqueueDynamicCache(ctx, download.DynamicEnqueueRequest{
				DynamicID: item.ID,
				Item:      &item,
				Source:    "queue",
			})
			if err != nil {
				return queueEnqueued{}, err
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, itemKey),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, title, cleanID)),
				reusedListPlan: true,
			}, nil
		},
	}
}

func (b *Backend) douyinDetailQueueCandidate(d douyin.WorkDetail, forUID, forName string) queueCandidate {
	detailCopy := cloneDouyinWorkDetail(&d)
	id := strings.TrimSpace(detailCopy.ID)
	key := douyinCacheKeyForKind(detailCopy.Kind, id)
	title := trimQueueSummaryTitle(firstNonEmpty(detailCopy.Title, detailCopy.Desc, id))
	if b != nil && b.douyinWorkCache != nil {
		b.douyinWorkCache.put(&detailCopy, b.preferredDouyinCodec())
	}
	return queueCandidate{
		key:         key,
		title:       title,
		uncacheable: detailCopy.Uncacheable || detailCopy.Kind == douyin.WorkKindUnsupported,
		inspectCached: func(meta library.ItemMetadata, queueOrigin string) cachedInspectDecision {
			return b.inspectDouyinCachedWorkDeferred(detailCopy, meta, queueOrigin, forUID, forName)
		},
		enqueue: func(ctx context.Context) (queueEnqueued, error) {
			var planPtr *download.WorkDownloadPlan
			if canReuseDouyinWorkPlan(&detailCopy) {
				if built, err := b.buildDouyinWorkPlanFromDetail(ctx, &detailCopy, b.currentWorkPlanOptions()); err == nil {
					planPtr = &built
				}
			}
			t, reusedPlan, err := b.enqueueDouyinWorkWithPlanInfo(ctx, id, "queue", forUID, forName, planPtr)
			if err != nil {
				return queueEnqueued{}, err
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, key),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, title, id)),
				reusedListPlan: reusedPlan,
			}, nil
		},
	}
}

// workQueueCandidate enqueues one work from account forUID's works list; a
// co-creation by someone else is stored under forUID's folder (DEC-063).
func (b *Backend) workQueueCandidate(w DouyinWorkCardDTO, forUID, forName string) queueCandidate {
	cand, _ := b.workQueueCandidateWithHit(w, forUID, forName)
	return cand
}

func (b *Backend) workQueueCandidateWithHit(w DouyinWorkCardDTO, forUID, forName string) (queueCandidate, bool) {
	id := strings.TrimSpace(w.ID)
	if b != nil && b.douyinWorkCache != nil && id != "" {
		if cached, ok := b.douyinWorkCache.get(id, b.preferredDouyinCodec()); ok {
			return b.douyinDetailQueueCandidate(*cached, forUID, forName), true
		}
	}
	key := w.CacheKey
	if key == "" && id != "" {
		key = douyinCacheKeyForKind(w.Kind, id)
	}
	title := trimQueueSummaryTitle(firstNonEmpty(w.Title, w.Desc, id))
	return queueCandidate{
		key:         key,
		title:       title,
		uncacheable: w.Uncacheable || w.Kind == "unsupported",
		enqueue: func(ctx context.Context) (queueEnqueued, error) {
			t, reusedPlan, err := b.enqueueDouyinWorkWithPlanInfo(ctx, id, "queue", forUID, forName, nil)
			if err != nil {
				return queueEnqueued{}, err
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, key),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, title, id)),
				reusedListPlan: reusedPlan,
			}, nil
		},
	}, false
}

func isWeiboNonOriginalPost(isRetweet, isFastRetweet bool, hasRetweeted bool, oriMid, ruleType string) bool {
	return isRetweet || isFastRetweet || hasRetweeted || strings.TrimSpace(oriMid) != "" || strings.EqualFold(strings.TrimSpace(ruleType), weibo.RuleTypeForward)
}

// weiboPostQueueCandidate converts a list-fetched Weibo post into a cache queue candidate.
// Full cache skips uncached retweets/fast-retweets while still running inspectCached on
// already-cached forwards encountered in lists (DEC-096), and reuses the in-memory list
// payload to build a download plan when complete (zero signed URLs on disk).
func (b *Backend) weiboPostQueueCandidate(p weibo.Post) queueCandidate {
	postCopy := p
	mid := strings.TrimSpace(postCopy.Mid)
	key := ""
	if mid != "" {
		key = weibo.PostItemKey(mid)
	}
	if b != nil && b.weiboPostCache != nil {
		b.weiboPostCache.put(&postCopy, b.preferredWeiboCodec(), b.currentWeiboMaxResolution(), b.weiboRemoveWatermarkEnabled())
	}
	title := trimQueueSummaryTitle(firstNonEmpty(postCopy.Text, postCopy.TextRaw, mid))
	nonOriginal := isWeiboNonOriginalPost(postCopy.IsRetweet, postCopy.IsFastRetweet, postCopy.Retweeted != nil, postCopy.OriMid, postCopy.RuleType)
	var inspectFn func(meta library.ItemMetadata, queueOrigin string) cachedInspectDecision
	if !postCopy.Unavailable {
		inspectFn = func(meta library.ItemMetadata, queueOrigin string) cachedInspectDecision {
			return b.inspectWeiboCachedPostDeferred(postCopy, meta, queueOrigin)
		}
	}
	return queueCandidate{
		key:           key,
		title:         title,
		uncacheable:   nonOriginal || postCopy.Unavailable,
		inspectCached: inspectFn,
		enqueue: func(ctx context.Context) (queueEnqueued, error) {
			var planPtr *download.WorkDownloadPlan
			calledEditHistoryAPI := false
			if canReuseWeiboPostPlan(&postCopy) {
				if built, err := b.buildWeiboWorkPlanFromPost(&postCopy); err == nil {
					calledAPI, _, stopErr := b.attachWeiboEditHistoryBestEffort(ctx, &postCopy, &built)
					calledEditHistoryAPI = calledAPI
					if stopErr != nil {
						return queueEnqueued{}, stopErr
					}
					planPtr = &built
				}
			}
			var existingVia *library.ItemVia
			if b != nil && b.lib != nil && key != "" {
				if existing, ok, gErr := b.lib.GetItem(key); gErr == nil && ok && existing.Via != nil {
					cp := *existing.Via
					existingVia = &cp
				}
			}
			t, reusedPlan, err := b.enqueueWeiboPostWithSourceInfo(ctx, mid, "queue", existingVia, planPtr)
			if err != nil {
				return queueEnqueued{}, err
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, key),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, title, mid)),
				reusedListPlan: reusedPlan && !calledEditHistoryAPI,
			}, nil
		},
	}
}

func (b *Backend) weiboPostViewQueueCandidate(p WeiboPostView) queueCandidate {
	cand, _ := b.weiboPostViewQueueCandidateWithHit(p)
	return cand
}

func (b *Backend) weiboPostViewQueueCandidateWithHit(p WeiboPostView) (queueCandidate, bool) {
	mid := strings.TrimSpace(p.Mid)
	if b != nil && b.weiboPostCache != nil && mid != "" {
		codec := b.preferredWeiboCodec()
		maxRes := b.currentWeiboMaxResolution()
		removeWM := b.weiboRemoveWatermarkEnabled()
		if cached, ok := b.weiboPostCache.get(mid, codec, maxRes, removeWM); ok {
			return b.weiboPostQueueCandidate(*cached), true
		}
		if pending, ok := b.weiboPostCache.getLongTextPending(mid, codec, maxRes, removeWM); ok {
			return b.weiboPostQueueCandidate(*pending), true
		}
	}
	key := p.CacheKey
	if key == "" && mid != "" {
		key = weibo.PostItemKey(mid)
	}
	title := trimQueueSummaryTitle(firstNonEmpty(p.Text, p.TextRaw, mid))
	nonOriginal := isWeiboNonOriginalPost(p.IsRetweet, p.IsFastRetweet, p.Retweeted != nil, p.OriMid, p.RuleType)
	var inspectFn func(meta library.ItemMetadata, queueOrigin string) cachedInspectDecision
	if !p.Unavailable && mid != "" {
		inspectFn = func(meta library.ItemMetadata, queueOrigin string) cachedInspectDecision {
			if meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
				return cachedInspectDecision{action: inspectSkipNoOp}
			}
			// Already-cached page-1 miss: probe individually on demand instead of
			// discarding all other cache-hit posts from page 1 (DEC-096 safe).
			return cachedInspectDecision{
				action: inspectProbePaced,
				enqueue: func(ctx context.Context) (queueEnqueued, error) {
					return b.probeMissedWeiboCachedPost(ctx, mid, meta, queueOrigin)
				},
			}
		}
	}
	return queueCandidate{
		key:           key,
		title:         title,
		uncacheable:   nonOriginal || p.Unavailable,
		inspectCached: inspectFn,
		enqueue: func(ctx context.Context) (queueEnqueued, error) {
			t, reusedPlan, err := b.enqueueWeiboPostWithSourceInfo(ctx, mid, "queue", nil, nil)
			if err != nil {
				return queueEnqueued{}, err
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, key),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, title, mid)),
				reusedListPlan: reusedPlan,
			}, nil
		},
	}, false
}

func (b *Backend) probeMissedWeiboCachedPost(ctx context.Context, mid string, meta library.ItemMetadata, queueOrigin string) (queueEnqueued, error) {
	itemKey := firstNonEmpty(meta.ItemKey, weibo.PostItemKey(mid))
	post, err := b.weibo.GetPost(ctx, mid, weibo.PostOptions{
		StreamOptions: weibo.StreamSelectOptions{
			PreferredCodec: b.preferredWeiboCodec(),
			MaxResolution:  b.currentWeiboMaxResolution(),
		},
	})
	if err != nil {
		isBlockedOrForbidden := site.IsKind(err, site.ErrKindForbidden) || site.IsKind(err, site.ErrKindBlocked)
		if site.IsKind(err, site.ErrKindUnavailable) || isBlockedOrForbidden {
			b.advanceVersionReleasedSkipAutoRecheck(itemKey)
			return queueEnqueued{itemKey: itemKey, probedNoTask: true, probeRejected: isBlockedOrForbidden}, nil
		}
		return queueEnqueued{}, err
	}
	if post == nil || post.Unavailable {
		b.advanceVersionReleasedSkipAutoRecheck(itemKey)
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}
	dec := b.inspectWeiboCachedPostDeferred(*post, meta, queueOrigin)
	if dec.postInspect != nil {
		dec.postInspect()
	}
	switch dec.action {
	case inspectConflict:
		if b.conflicts != nil {
			if built, bErr := b.buildWeiboWorkPlanFromPost(post); bErr == nil {
				_, _, _ = b.attachWeiboEditHistoryBestEffort(ctx, post, &built)
				b.stashConflictPrefetch(dec.conflict.ItemKey, sanitizeConflictFingerprint(dec.conflict.RemoteFingerprint), conflictPrefetchedPayload{
					Site:     site.Weibo,
					WorkPlan: &built,
				})
			}
			if saved, changed, cErr := b.conflicts.recordOrUpdate(dec.conflict); cErr == nil {
				if changed || saved.StageState == ConflictStageStatePending {
					b.notifyConflictPreCache(saved.Site)
				}
				if changed && b.events != nil {
					b.events.PublishSite(EventCacheConflictsChanged, saved.Site, saved.ItemKey)
				}
			}
		}
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	case inspectEnqueue, inspectProbePaced:
		var planPtr *download.WorkDownloadPlan
		if built, bErr := b.buildWeiboWorkPlanFromPost(post); bErr == nil {
			if _, _, stopErr := b.attachWeiboEditHistoryBestEffort(ctx, post, &built); stopErr != nil {
				return queueEnqueued{}, stopErr
			}
			planPtr = &built
		}
		var existingVia *library.ItemVia
		if meta.Via != nil {
			cp := *meta.Via
			existingVia = &cp
		}
		t, _, eErr := b.enqueueWeiboPostWithSourceInfo(ctx, mid, "queue", existingVia, planPtr)
		if eErr != nil {
			return queueEnqueued{}, eErr
		}
		return queueEnqueued{
			taskIDs: []string{t.TaskID},
			itemKey: firstNonEmpty(t.ItemKey, itemKey),
			title:   trimQueueSummaryTitle(firstNonEmpty(t.Title, post.Text, mid)),
		}, nil
	default:
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}
}

// isXNonOriginalPost reports whether an X post is a pure retweet that should be
// skipped by manual and periodic full-cache sweeps (DEC-091). Quote posts
// (self-quotes and quoting others) carry the author's own commentary/media and
// are included in full cache and DEC-076 completeness inspection.
func isXNonOriginalPost(isRetweet, isQuote, hasRetweeted, hasQuoted bool, ruleType string) bool {
	if isRetweet || hasRetweeted {
		return true
	}
	if isQuote || hasQuoted {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(ruleType), x.RuleTypeForward)
}

// xPostQueueCandidate converts a list-fetched X post into a cache queue candidate.
// Full cache includes original posts and quote posts, skips uncached pure retweets
// while still inspecting already-cached retweets (DEC-091, DEC-096), and reuses
// the in-memory list payload to build a download plan when complete.
func (b *Backend) xPostQueueCandidate(p x.Post) queueCandidate {
	postCopy := p
	id := strings.TrimSpace(postCopy.ID)
	key := ""
	if id != "" {
		key = x.PostItemKey(id)
	}
	if b != nil && b.xPostCache != nil {
		b.xPostCache.put(&postCopy, false)
	}
	title := trimQueueSummaryTitle(firstNonEmpty(postCopy.Text, id))
	nonOriginal := isXNonOriginalPost(postCopy.IsRetweet, postCopy.IsQuote, postCopy.Retweeted != nil, postCopy.Quoted != nil, postCopy.RuleType)
	var inspectFn func(meta library.ItemMetadata, queueOrigin string) cachedInspectDecision
	if !postCopy.Unavailable {
		inspectFn = func(meta library.ItemMetadata, queueOrigin string) cachedInspectDecision {
			return b.inspectXCachedPostDeferred(postCopy, meta, queueOrigin)
		}
	}
	return queueCandidate{
		key:           key,
		title:         title,
		uncacheable:   nonOriginal || postCopy.Unavailable,
		inspectCached: inspectFn,
		enqueue: func(ctx context.Context) (queueEnqueued, error) {
			var planPtr *download.WorkDownloadPlan
			if canReuseXPostPlan(&postCopy, false) {
				if built, err := b.buildXWorkPlanFromPost(&postCopy); err == nil {
					planPtr = &built
				}
			}
			var existingVia *library.ItemVia
			if b != nil && b.lib != nil && key != "" {
				if existing, ok, gErr := b.lib.GetItem(key); gErr == nil && ok && existing.Via != nil {
					cp := *existing.Via
					existingVia = &cp
				}
			}
			t, reusedPlan, err := b.enqueueXPostWithSourceInfo(ctx, id, "queue", existingVia, planPtr)
			if err != nil {
				return queueEnqueued{}, err
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, key),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, title, id)),
				reusedListPlan: reusedPlan,
			}, nil
		},
	}
}

func (b *Backend) xPostDTOQueueCandidate(p XPostDTO) queueCandidate {
	cand, _ := b.xPostDTOQueueCandidateWithHit(p)
	return cand
}

func (b *Backend) xPostDTOQueueCandidateWithHit(p XPostDTO) (queueCandidate, bool) {
	id := strings.TrimSpace(p.ID)
	if b != nil && b.xPostCache != nil && id != "" {
		if cached, ok := b.xPostCache.get(id); ok {
			return b.xPostQueueCandidate(*cached), true
		}
	}
	key := p.CacheKey
	if key == "" && id != "" {
		key = x.PostItemKey(id)
	}
	title := trimQueueSummaryTitle(firstNonEmpty(p.Text, id))
	nonOriginal := isXNonOriginalPost(p.IsRetweet, p.IsQuote, p.Retweeted != nil, p.Quoted != nil, p.RuleType)
	return queueCandidate{
		key:         key,
		title:       title,
		uncacheable: nonOriginal || p.Unavailable,
		enqueue: func(ctx context.Context) (queueEnqueued, error) {
			t, reusedPlan, err := b.enqueueXPostWithSourceInfo(ctx, id, "queue", nil, nil)
			if err != nil {
				return queueEnqueued{}, err
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, key),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, title, id)),
				reusedListPlan: reusedPlan,
			}, nil
		},
	}, false
}

func trimQueueSummaryTitle(s string) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if utf8.RuneCountInString(s) > 80 {
		r := []rune(s)
		return string(r[:80]) + "…"
	}
	return s
}
