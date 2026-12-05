package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
)

const (
	bilibiliRecheckCooldown = 7 * 24 * time.Hour
	conflictUnchangedSuffix = "（本地原文件未改动）"
)

var errConflictBusy = errors.New("该内容冲突正在处理中")

// ListCacheConflicts returns all unresolved (pending/resolving/failed) cache conflicts
// sorted newest DetectedAt first, with local AvatarKey and ReasonLabel populated.
func (b *Backend) ListCacheConflicts() ([]CacheConflictDTO, error) {
	if b == nil {
		return nil, nil
	}
	if err := b.requireDesktop(); err != nil {
		return nil, err
	}
	if b.conflicts == nil {
		return nil, nil
	}
	b.reconcileLegacyInlineURLConflicts()
	recs := b.conflicts.snapshotSorted()
	out := make([]CacheConflictDTO, 0, len(recs))
	for _, r := range recs {
		authorUID := r.AuthorUID
		authorName := r.AuthorName
		title := r.Title
		if (authorUID == "" || authorName == "" || title == "" || title == r.TargetID) && b.lib != nil {
			if meta, ok, err := b.lib.GetItemMetaOnly(r.ItemKey); err == nil && ok {
				if authorUID == "" {
					authorUID = itemAuthorUIDString(meta)
				}
				if authorName == "" {
					authorName = strings.TrimSpace(meta.Author.Name)
				}
				if title == "" || title == r.TargetID {
					title = firstNonEmpty(meta.Title, meta.Desc, meta.Text, title)
				}
			}
		}
		avatarKey := ""
		if authorUID != "" {
			avatarKey = b.AccountAvatarPath(r.Site, authorUID)
		}
		out = append(out, CacheConflictDTO{
			ID:                r.ID,
			ItemKey:           r.ItemKey,
			Site:              r.Site,
			Kind:              r.Kind,
			TargetID:          r.TargetID,
			AuthorUID:         authorUID,
			AuthorName:        authorName,
			AvatarKey:         avatarKey,
			Title:             title,
			DetectedAt:        r.DetectedAt,
			Origin:            r.Origin,
			ReasonKind:        r.ReasonKind,
			ReasonLabel:       ConflictReasonLabel(r.ReasonKind),
			LocalSummary:      r.LocalSummary,
			RemoteSummary:     r.RemoteSummary,
			RemoteFingerprint: r.RemoteFingerprint,
			State:             r.State,
			LastError:         r.LastError,
		})
	}
	return out, nil
}

// PendingCacheConflictCount returns the count of unresolved cache conflicts for the Tasks sidebar.
func (b *Backend) PendingCacheConflictCount() int {
	if b == nil || b.requireDesktop() != nil || b.conflicts == nil {
		return 0
	}
	b.reconcileLegacyInlineURLConflicts()
	return b.conflicts.count()
}

func (b *Backend) hasActiveConflictResolutions() bool {
	if b == nil || b.conflicts == nil {
		return false
	}
	s := b.conflicts
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.records {
		if s.records[i].State == ConflictStateResolving {
			return true
		}
	}
	return false
}

func validateConflictChoice(choice string) (string, error) {
	switch strings.TrimSpace(choice) {
	case ConflictKeepLocal:
		return ConflictKeepLocal, nil
	case ConflictKeepBoth:
		return ConflictKeepBoth, nil
	case ConflictUseRemote:
		return ConflictUseRemote, nil
	default:
		return "", &site.Error{
			Kind:    site.ErrKindBadRequest,
			Message: "不支持的冲突处理方式",
		}
	}
}

// ResolveCacheConflict applies choice ("keep_both", "keep_local", or "use_remote") to conflict id.
func (b *Backend) ResolveCacheConflict(ctx context.Context, id, choice string) error {
	if b == nil {
		return nil
	}
	if err := b.requireDesktop(); err != nil {
		return err
	}
	normChoice, err := validateConflictChoice(choice)
	if err != nil {
		return err
	}
	if b.conflicts == nil {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该内容冲突记录"}
	}
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "冲突记录编号不能为空"}
	}

	// "保留本地": zero network calls, zero CacheDir mutations; record ignored fingerprint and remove conflict.
	if normChoice == ConflictKeepLocal {
		var rec cacheConflictRecord
		s := b.conflicts
		s.mu.Lock()
		idx := -1
		for i := range s.records {
			if s.records[i].ID == cleanID {
				idx = i
				rec = s.records[i]
				break
			}
		}
		if idx < 0 {
			s.mu.Unlock()
			return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该内容冲突记录"}
		}
		if rec.State == ConflictStateResolving {
			s.mu.Unlock()
			return fmt.Errorf("%w", errConflictBusy)
		}
		fp := sanitizeConflictFingerprint(rec.RemoteFingerprint)
		if fp == "" {
			fp = sanitizeConflictFingerprint(rec.ReasonKind + "|" + rec.RemoteSummary)
		}
		prevRecords := append([]cacheConflictRecord(nil), s.records...)
		prevIgnored, hadPrevIgnored := s.ignored[rec.ItemKey]
		s.ignored[rec.ItemKey] = IgnoredRevision{
			RemoteFingerprint: fp,
			IgnoredAt:         s.nowRFC3339(),
		}
		s.records = append(s.records[:idx], s.records[idx+1:]...)
		if saveErr := s.saveLocked(); saveErr != nil {
			s.records = prevRecords
			if hadPrevIgnored {
				s.ignored[rec.ItemKey] = prevIgnored
			} else {
				delete(s.ignored, rec.ItemKey)
			}
			s.mu.Unlock()
			return saveErr
		}
		s.mu.Unlock()
		b.cleanupConflictDownloadTasks([]string{rec.ItemKey})
		if b.events != nil {
			b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
		}
		return nil
	}

	// "保留两版" / "用新版替换": check migration barrier atomically under s.mu
	// before transitioning state to Resolving, and verify site login before
	// touching conflict state or V1!
	s := b.conflicts
	s.mu.Lock()
	if err := b.cacheMigrationBlockErr(); err != nil {
		s.mu.Unlock()
		return err
	}
	idx := -1
	var rec cacheConflictRecord
	for i := range s.records {
		if s.records[i].ID == cleanID {
			idx = i
			rec = s.records[i]
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该内容冲突记录"}
	}
	if rec.State == ConflictStateResolving {
		s.mu.Unlock()
		return fmt.Errorf("%w", errConflictBusy)
	}
	siteID, sErr := normalizeExplicitSiteID(rec.Site)
	if sErr != nil {
		s.mu.Unlock()
		return sErr
	}
	if authErr := b.requireSiteLogin(siteID); authErr != nil {
		s.mu.Unlock()
		return authErr
	}

	prevState := s.records[idx].State
	prevLastErr := s.records[idx].LastError
	s.records[idx].State = ConflictStateResolving
	s.records[idx].LastError = ""
	if saveErr := s.saveLocked(); saveErr != nil {
		s.records[idx].State = prevState
		s.records[idx].LastError = prevLastErr
		s.mu.Unlock()
		return saveErr
	}
	rec = s.records[idx]
	s.mu.Unlock()

	if b.events != nil {
		b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
	}

	execErr := b.executeConflictResolution(ctx, rec, siteID, normChoice)
	if execErr == nil {
		s.mu.Lock()
		for i := range s.records {
			if s.records[i].ID == cleanID {
				s.records = append(s.records[:i], s.records[i+1:]...)
				_ = s.saveLocked()
				break
			}
		}
		s.mu.Unlock()
		b.cleanupConflictDownloadTasks([]string{rec.ItemKey})
		if b.events != nil {
			b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
		}
		return nil
	}

	formattedErr := b.formatConflictFailure(execErr)
	s.mu.Lock()
	for i := range s.records {
		if s.records[i].ID == cleanID {
			s.records[i].State = ConflictStateFailed
			s.records[i].LastError = formattedErr
			_ = s.saveLocked()
			break
		}
	}
	s.mu.Unlock()
	if b.events != nil {
		b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
	}
	return execErr
}

func (b *Backend) cleanupConflictDownloadTasks(itemKeys []string) {
	if b == nil || b.profile == ProfileRemote || b.dl == nil || len(itemKeys) == 0 {
		return
	}
	removed, err := b.dl.RemoveConflictTasksByItemKeys(itemKeys)
	if err != nil {
		b.logError("conflicts.cleanup_download_tasks", err)
		return
	}
	if removed > 0 && b.events != nil {
		b.events.Publish(EventTaskUpdated, "conflict_resolved")
	}
}

func (b *Backend) reconcileOrphanConflictTasks() {
	if b == nil || b.profile == ProfileRemote || b.dl == nil || b.conflicts == nil {
		return
	}
	active := b.conflicts.snapshotSorted()
	activeKeys := make([]string, 0, len(active)*2)
	for _, r := range active {
		if k := strings.TrimSpace(r.ItemKey); k != "" {
			activeKeys = append(activeKeys, k)
		}
		if s := strings.TrimSpace(r.Site); s != "" && strings.TrimSpace(r.Kind) != "" && strings.TrimSpace(r.TargetID) != "" {
			activeKeys = append(activeKeys, library.CanonicalItemKey(s, r.Kind, r.TargetID))
		}
	}
	removed, err := b.dl.RemoveOrphanConflictTasks(activeKeys)
	if err != nil {
		b.logError("conflicts.reconcile_orphan_tasks", err)
		return
	}
	if removed > 0 && b.events != nil {
		b.events.Publish(EventTaskUpdated, "conflict_orphans_cleaned")
	}
}

// ResolveAllCacheConflicts applies choice across all pending/failed conflicts.
func (b *Backend) ResolveAllCacheConflicts(ctx context.Context, choice string) (ConflictBatchResult, error) {
	if b == nil {
		return ConflictBatchResult{}, nil
	}
	if err := b.requireDesktop(); err != nil {
		return ConflictBatchResult{}, err
	}
	if strings.TrimSpace(choice) == "" {
		choice = DefaultConflictChoice
	}
	normChoice, err := validateConflictChoice(choice)
	if err != nil {
		return ConflictBatchResult{}, err
	}
	if b.conflicts == nil {
		return ConflictBatchResult{}, nil
	}
	if normChoice != ConflictKeepLocal {
		if err := b.cacheMigrationBlockErr(); err != nil {
			return ConflictBatchResult{}, err
		}
	}

	snapshot := b.conflicts.snapshotSorted()
	var res ConflictBatchResult
	for _, item := range snapshot {
		if ctx != nil && ctx.Err() != nil && normChoice != ConflictKeepLocal {
			return res, ctx.Err()
		}
		curState, exists := b.conflictStateByID(item.ID)
		if !exists {
			continue
		}
		if curState == ConflictStateResolving {
			res.SkippedBusy++
			continue
		}
		if normChoice != ConflictKeepLocal {
			siteID, sErr := normalizeExplicitSiteID(item.Site)
			if sErr == nil && b.requireSiteLogin(siteID) != nil {
				res.SkippedAuth++
				continue
			}
		}
		rErr := b.ResolveCacheConflict(ctx, item.ID, normChoice)
		switch {
		case rErr == nil:
			res.Applied++
		case errors.Is(rErr, errConflictBusy):
			res.SkippedBusy++
		case site.IsKind(rErr, site.ErrKindAuthRequired) || bilibili.IsKind(rErr, bilibili.ErrKindAuthRequired):
			res.SkippedAuth++
		default:
			res.Failed++
		}
	}
	return res, nil
}

func (b *Backend) conflictStateByID(id string) (string, bool) {
	if b == nil || b.conflicts == nil {
		return "", false
	}
	b.conflicts.mu.Lock()
	defer b.conflicts.mu.Unlock()
	for _, r := range b.conflicts.records {
		if r.ID == id {
			return r.State, true
		}
	}
	return "", false
}

func (b *Backend) formatConflictFailure(err error) string {
	var msg string
	if err != nil {
		msg = err.Error()
	}
	if b != nil && b.conflicts != nil {
		msg = b.conflicts.sanitizeText(msg)
	} else {
		msg = sanitizeConflictText(msg)
	}
	msg = strings.TrimRight(strings.TrimSpace(msg), "。.；;")
	if msg == "" {
		msg = "处理内容冲突失败"
	}
	if !strings.HasSuffix(msg, conflictUnchangedSuffix) {
		msg += conflictUnchangedSuffix
	}
	return msg
}

func wrapDegradedIfRemoteInvalid(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrRemoteDegradedRefused) {
		return err
	}
	if site.IsKind(err, site.ErrKindUnavailable) ||
		site.IsKind(err, site.ErrKindForbidden) ||
		site.IsKind(err, site.ErrKindBlocked) ||
		bilibili.IsKind(err, bilibili.ErrKindUnavailable) ||
		bilibili.IsKind(err, bilibili.ErrKindForbidden) {
		return fmt.Errorf("%w：%v", ErrRemoteDegradedRefused, err)
	}
	return err
}

func (b *Backend) executeConflictResolution(ctx context.Context, rec cacheConflictRecord, siteID site.ID, choice string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	resCtx := download.WithConflictResolution(ctx, choice)

	var localMeta library.ItemMetadata
	var hasLocal bool
	if b.lib != nil {
		localMeta, hasLocal, _ = b.lib.GetItem(rec.ItemKey)
	}
	localHadMedia := hasLocal && hasValidLocalMedia(localMeta)
	via := rec.Via
	if via == nil && hasLocal && localMeta.Via != nil {
		cp := *localMeta.Via
		via = &cp
	}

	switch siteID {
	case site.Bilibili:
		if rec.Kind == "video" {
			vd, err := b.bili.VideoDetail(resCtx, rec.TargetID)
			if err != nil {
				return wrapDegradedIfRemoteInvalid(err)
			}
			if vd.IsUpowerLocked() {
				return wrapDegradedIfRemoteInvalid(bilibili.NewUpowerLockedError("/x/web-interface/wbi/view"))
			}
			if len(vd.Pages) == 0 {
				return fmt.Errorf("%w：源站视频已无可用分P", ErrRemoteDegradedRefused)
			}
			// Pre-probe P1 PlayURL so preview-only / restricted videos are hard-blocked before enqueueing,
			// unless P1's CID already exists as a verified local V1 part (mixed V2 edit Invariant #3, where
			// executeBilibiliVideoConflictReplace reuses local P1 even if P1's remote PlayURL expired).
			if !localMetaHasVerifiedPartCID(localMeta, vd.Pages[0].CID) {
				probeOpts := b.bilibiliPlaySelectionOpts()
				probeOpts.ExpectedDurationSec = vd.Pages[0].Duration
				playPlan, pErr := b.bili.PlayURL(resCtx, vd.BVID, vd.Pages[0].CID, probeOpts)
				if pErr != nil {
					return wrapDegradedIfRemoteInvalid(pErr)
				}
				b.cacheBilibiliPlayPlan(vd.BVID, vd.Pages[0].CID, probeOpts, &playPlan)
			}
			var forMid int64
			if via != nil && via.Reason == library.ViaCollab {
				forMid, _ = strconv.ParseInt(strings.TrimSpace(via.UID), 10, 64)
			}
			tasks, err := b.EnqueueVideoCache(resCtx, download.VideoEnqueueRequest{
				BVID:   vd.BVID,
				Detail: &vd,
				Source: "manual",
				ForMid: forMid,
			})
			if err != nil {
				return wrapDegradedIfRemoteInvalid(err)
			}
			ids := make([]string, 0, len(tasks))
			for _, t := range tasks {
				ids = append(ids, t.TaskID)
			}
			return b.waitConflictTasks(resCtx, ids)
		}

		dyn, err := b.bili.DynamicDetail(resCtx, rec.TargetID)
		if err != nil {
			return wrapDegradedIfRemoteInvalid(err)
		}
		if dyn.Degraded || dyn.Blocked {
			return fmt.Errorf("%w：源站动态已不可用或受限", ErrRemoteDegradedRefused)
		}
		if hasLocal && hasSnapshotMedia(localMeta, "orig.json") && dyn.Origin == nil {
			return fmt.Errorf("%w：转发原动态已在源站失效", ErrRemoteDegradedRefused)
		}
		effImgs, effVids := effectiveBiliDynamicMedia(dyn)
		if localHadMedia && len(effImgs) == 0 && len(effVids) == 0 {
			return fmt.Errorf("%w：源站动态已无有效媒体附件", ErrRemoteDegradedRefused)
		}
		t, err := b.EnqueueDynamicCache(resCtx, download.DynamicEnqueueRequest{
			DynamicID: dyn.ID,
			Item:      &dyn,
			Source:    "manual",
		})
		if err != nil {
			return wrapDegradedIfRemoteInvalid(err)
		}
		return b.waitConflictTasks(resCtx, []string{t.TaskID})

	case site.Douyin:
		detail, err := b.douyin.GetWorkDetail(resCtx, rec.TargetID, douyin.StreamSelectOptions{
			PreferredCodec: b.preferredDouyinCodec(),
		})
		if err != nil {
			return wrapDegradedIfRemoteInvalid(err)
		}
		if detail == nil || detail.Uncacheable || detail.Kind == douyin.WorkKindUnsupported {
			reason := "源站作品当前受限或不可缓存"
			if detail != nil && strings.TrimSpace(detail.UncacheableReason) != "" {
				reason = detail.UncacheableReason
			}
			return fmt.Errorf("%w：%s", ErrRemoteDegradedRefused, reason)
		}
		if localHadMedia {
			if detail.Kind == douyin.WorkKindNote && len(detail.Pages) == 0 {
				return fmt.Errorf("%w：源站图文已无有效页面", ErrRemoteDegradedRefused)
			}
			if detail.Kind == douyin.WorkKindVideo && (detail.Video == nil || len(detail.Video.URLs) == 0) {
				return fmt.Errorf("%w：源站视频已无可用播放流", ErrRemoteDegradedRefused)
			}
		}
		plan, err := b.buildDouyinWorkPlanFromDetail(resCtx, detail, b.currentWorkPlanOptions())
		if err != nil {
			return wrapDegradedIfRemoteInvalid(err)
		}
		plan.ConflictResolution = choice
		var forUID, forName string
		if via != nil && via.Reason == library.ViaCollab {
			forUID, forName = via.UID, via.Name
		}
		t, err := b.enqueueDouyinWorkWithPlan(resCtx, rec.TargetID, "manual", forUID, forName, &plan)
		if err != nil {
			return wrapDegradedIfRemoteInvalid(err)
		}
		return b.waitConflictTasks(resCtx, []string{t.TaskID})

	case site.Weibo:
		postOpt := weibo.PostOptions{
			StreamOptions: weibo.StreamSelectOptions{
				PreferredCodec: b.preferredWeiboCodec(),
				MaxResolution:  b.currentWeiboMaxResolution(),
			},
		}
		if rec.Kind == "video" {
			oid := rec.TargetID
			if strings.HasPrefix(oid, "1034_") {
				oid = "1034:" + strings.TrimPrefix(oid, "1034_")
			}
			vr, err := b.weibo.GetVideo(resCtx, oid, postOpt)
			if err != nil {
				return wrapDegradedIfRemoteInvalid(err)
			}
			if vr == nil || (vr.HostPost == nil && (vr.Video == nil || vr.Video.Selected == nil || strings.TrimSpace(vr.Video.Selected.URL) == "")) {
				return fmt.Errorf("%w：源站微博视频已失效", ErrRemoteDegradedRefused)
			}
			var plan download.WorkDownloadPlan
			if vr.HostPost != nil {
				plan, err = b.buildWeiboWorkPlanFromPost(vr.HostPost)
				if err == nil {
					_, _, _ = b.attachWeiboEditHistoryBestEffort(resCtx, vr.HostPost, &plan)
				}
			} else {
				plan, err = b.buildWeiboWorkPlanFromStandaloneVideo(vr)
			}
			if err != nil {
				return wrapDegradedIfRemoteInvalid(err)
			}
			plan.ConflictResolution = choice
			t, err := b.enqueueWeiboVideoWithPlan(resCtx, oid, &plan)
			if err != nil {
				return wrapDegradedIfRemoteInvalid(err)
			}
			b.onManualSiteRequestSuccess(site.Weibo)
			return b.waitConflictTasks(resCtx, []string{t.TaskID})
		}

		post, err := b.weibo.GetPost(resCtx, rec.TargetID, postOpt)
		if err != nil {
			return wrapDegradedIfRemoteInvalid(err)
		}
		if post == nil || post.Unavailable {
			reason := "源站微博已不可见或已删除"
			if post != nil && strings.TrimSpace(post.UnavailableReason) != "" {
				reason = post.UnavailableReason
			}
			return fmt.Errorf("%w：%s", ErrRemoteDegradedRefused, reason)
		}
		if post.Retweeted != nil && post.Retweeted.Unavailable && hasLocal && localMeta.Origin != nil && !localMeta.Origin.Unavailable {
			return fmt.Errorf("%w：源站转发原帖已失效", ErrRemoteDegradedRefused)
		}
		imgs, vid := post.EffectiveMedia()
		if localHadMedia && len(imgs) == 0 && (vid == nil || vid.Selected == nil || strings.TrimSpace(vid.Selected.URL) == "") {
			return fmt.Errorf("%w：源站微博已无有效媒体附件", ErrRemoteDegradedRefused)
		}
		plan, err := b.buildWeiboWorkPlanFromPost(post)
		if err != nil {
			return wrapDegradedIfRemoteInvalid(err)
		}
		plan.ConflictResolution = choice
		t, err := b.enqueueWeiboPostWithSource(resCtx, rec.TargetID, "manual", via, &plan)
		if err != nil {
			return wrapDegradedIfRemoteInvalid(err)
		}
		return b.waitConflictTasks(resCtx, []string{t.TaskID})

	case site.X:
		post, err := b.x.GetPost(resCtx, rec.TargetID)
		if err != nil {
			return wrapDegradedIfRemoteInvalid(err)
		}
		if post == nil || post.Unavailable || post.IsPreviewDisplay {
			reason := "源站帖子已不可用或仅展示付费预览"
			if post != nil && strings.TrimSpace(post.UnavailableReason) != "" {
				reason = post.UnavailableReason
			}
			return fmt.Errorf("%w：%s", ErrRemoteDegradedRefused, reason)
		}
		if post.OriginUnavailable && hasLocal && localMeta.Origin != nil && !localMeta.Origin.Unavailable {
			return fmt.Errorf("%w：源站引用或转推原帖已失效", ErrRemoteDegradedRefused)
		}
		if localHadMedia && !xPostHasValidDownloadableMedia(post) {
			return fmt.Errorf("%w：源站帖子已无有效可下载媒体", ErrRemoteDegradedRefused)
		}
		plan, err := b.buildXWorkPlanFromPost(post)
		if err != nil {
			return wrapDegradedIfRemoteInvalid(err)
		}
		plan.ConflictResolution = choice
		t, err := b.enqueueXPostWithSource(resCtx, rec.TargetID, "manual", via, &plan)
		if err != nil {
			return wrapDegradedIfRemoteInvalid(err)
		}
		return b.waitConflictTasks(resCtx, []string{t.TaskID})

	default:
		return &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "不支持的站点"}
	}
}

func localMetaHasVerifiedPartCID(meta library.ItemMetadata, cid int64) bool {
	if cid <= 0 || strings.TrimSpace(meta.ItemDir) == "" {
		return false
	}
	for _, lp := range meta.Parts {
		if lp.CID != cid || strings.TrimSpace(lp.File) == "" {
			continue
		}
		for _, mf := range meta.Media {
			if strings.EqualFold(mf.Path, lp.File) && library.VerifyMediaFile(meta.ItemDir, mf, true) {
				return true
			}
		}
	}
	return false
}

func (b *Backend) waitConflictTasks(ctx context.Context, taskIDs []string) error {
	if len(taskIDs) == 0 {
		return nil
	}
	if b.dl != nil {
		if err := b.dl.WaitTasks(ctx, taskIDs...); err != nil {
			return wrapDegradedIfRemoteInvalid(err)
		}
	}
	wakeCh := make(chan struct{}, 1)
	unsub := b.SubscribeEvents(func(ev Event) {
		if ev.Type == EventTaskUpdated || ev.Type == EventLibraryChanged {
			select {
			case wakeCh <- struct{}{}:
			default:
			}
		}
	})
	defer unsub()

	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()

	for {
		allDone := true
		for _, taskID := range taskIDs {
			t, ok, err := b.lookupConflictTask(taskID)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("未找到冲突处理下载任务 %s", taskID)
			}
			switch t.Status {
			case "queued", "running", "downloading", "muxing":
				allDone = false
			case "completed":
				// Succeeded.
			default: // "partial", "failed", "canceled", "paused"
				msg := firstNonEmpty(t.ErrorMessage, t.LastError, "冲突处理下载未完成")
				if strings.Contains(msg, ErrRemoteDegradedRefused.Error()) ||
					strings.Contains(msg, "已拒绝覆盖本地缓存") ||
					strings.Contains(msg, download.WeiboImageUnavailableReason) ||
					strings.Contains(msg, download.XHLSOnlyMissingReason) ||
					t.ErrorKind == site.ErrKindUnavailable ||
					t.ErrorKind == site.ErrKindForbidden ||
					t.ErrorKind == site.ErrKindBlocked {
					return fmt.Errorf("%w：%s", ErrRemoteDegradedRefused, msg)
				}
				if strings.Contains(msg, download.ErrConflictDetected.Error()) {
					return fmt.Errorf("%w：%s", download.ErrConflictDetected, msg)
				}
				return errors.New(msg)
			}
		}
		if allDone {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wakeCh:
		case <-ticker.C:
		}
	}
}

func (b *Backend) lookupConflictTask(taskID string) (download.Task, bool, error) {
	if detail, ok, err := b.TaskDetail(taskID); err == nil && ok {
		return detail.Task, true, nil
	}
	if tasks, err := b.ListDownloadTasks(); err == nil {
		for _, t := range tasks {
			if t.TaskID == taskID {
				return t, true, nil
			}
		}
	}
	if b.dl != nil {
		return b.dl.GetTask(taskID)
	}
	return download.Task{}, false, nil
}

func (b *Backend) bilibiliPlaySelectionOpts() bilibili.PlaySelectionOptions {
	if b == nil || b.settings == nil {
		return bilibili.PlaySelectionOptions{TargetQn: 127}
	}
	dlCfg := b.settings.Get().Download
	return bilibili.PlaySelectionOptions{
		CodecOrder:          append([]string(nil), dlCfg.CodecOrder...),
		PreferredCodec:      dlCfg.PreferredVideoCodec,
		PreferLosslessAudio: dlCfg.PreferLosslessAudio,
		PreferDolbyAudio:    dlCfg.PreferDolbyAudio,
		TargetQn:            parseBilibiliQualityCap(dlCfg.VideoQuality),
	}
}

func parseBilibiliQualityCap(videoQuality string) int {
	return bilibili.TargetQnForSetting(videoQuality)
}

// --- 4-Site Quota-Safe fullCache & cache-queue Re-Inspection ---

type cachedInspectAction int

const (
	inspectSkipNoOp cachedInspectAction = iota
	inspectEnqueue
	inspectConflict
	inspectProbePaced
)

type cachedInspectDecision struct {
	action                  cachedInspectAction
	conflict                cacheConflictRecord
	enqueue                 func(ctx context.Context) (queueEnqueued, error)
	postInspect             func()
	postInspectRefreezeOnly bool
	qualityChecked          bool
}

// finalizeVersionReleasedInspectDecision ensures that when a version-released
// item (SkipAutoRecheck == true && SkipAutoRecheckVersion < targetStd) finishes
// inspection as a no-op or conflict, its SkipAutoRecheckVersion is silently
// advanced to the active SiteCacheStandardVersion in postInspect (keeping
// SkipAutoRecheck = true and IgnoredMissing intact) so subsequent sweeps never
// re-probe it in an infinite loop.
func (b *Backend) finalizeVersionReleasedInspectDecision(meta library.ItemMetadata, dec cachedInspectDecision) cachedInspectDecision {
	if b == nil || !library.IsAutoRecheckVersionReleased(meta) {
		return dec
	}
	if dec.action != inspectSkipNoOp && dec.action != inspectConflict {
		return dec
	}
	itemKey := strings.TrimSpace(meta.ItemKey)
	if itemKey == "" {
		return dec
	}
	origPost := dec.postInspect
	dec.postInspectRefreezeOnly = (origPost == nil)
	dec.postInspect = func() {
		if origPost != nil {
			origPost()
		}
		b.advanceVersionReleasedSkipAutoRecheck(itemKey)
	}
	return dec
}

// finalizeDelayedQualityRecheckDecision stamps QualityRecheckedAt in postInspect
// when a full_cache sweep inspects a recently cached item after its delayed
// quality window has elapsed, avoiding a redundant quality_recheck probe (#297).
func (b *Backend) finalizeDelayedQualityRecheckDecision(meta library.ItemMetadata, queueOrigin string, eligible bool, dec cachedInspectDecision) cachedInspectDecision {
	if b == nil || !eligible || queueOrigin != QueueOriginFullCache {
		return dec
	}
	if dec.action != inspectSkipNoOp && dec.action != inspectConflict {
		return dec
	}
	now := b.currentQualityRecheckNow()
	if !shouldStampQualityRecheckedAt(meta, now) {
		return dec
	}
	itemKey := strings.TrimSpace(meta.ItemKey)
	if itemKey == "" {
		return dec
	}
	origPost := dec.postInspect
	dec.postInspectRefreezeOnly = (origPost == nil || dec.postInspectRefreezeOnly)
	dec.postInspect = func() {
		if origPost != nil {
			origPost()
		}
		b.stampQualityRecheckedAtIfDue(itemKey, now)
	}
	return dec
}

func hasValidLocalCache(meta library.ItemMetadata) bool {
	if meta.Status == "complete" {
		return true
	}
	return hasValidLocalMedia(meta)
}

func hasValidLocalMedia(meta library.ItemMetadata) bool {
	for _, p := range meta.Parts {
		if strings.TrimSpace(p.File) != "" {
			return true
		}
	}
	if meta.DouyinVideo != nil && strings.TrimSpace(meta.DouyinVideo.File) != "" {
		return true
	}
	for _, np := range meta.NotePages {
		if strings.TrimSpace(np.Image) != "" || strings.TrimSpace(np.Video) != "" || strings.TrimSpace(np.Motion) != "" {
			return true
		}
	}
	for _, m := range meta.Media {
		if m.Role == "video" || m.Role == "image" || m.Role == "motion" {
			if strings.TrimSpace(m.Path) != "" {
				return true
			}
		}
	}
	return false
}

func hasSnapshotMedia(meta library.ItemMetadata, relPath string) bool {
	for _, m := range meta.Media {
		if m.Path == relPath {
			return true
		}
	}
	return false
}

func countMediaByRole(files []library.MediaFile, role string) int {
	n := 0
	for _, f := range files {
		if f.Role == role {
			n++
		}
	}
	return n
}

func shortEdgePixels(w, h int) int {
	if w > 0 && h > 0 {
		return min(w, h)
	}
	if w > 0 {
		return w
	}
	return h
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func durationDiffExceeds(localSec, remoteSec int) bool {
	if localSec <= 0 || remoteSec <= 0 {
		return false
	}
	tol := max(2, int(float64(localSec)*0.03+0.5))
	return absInt(localSec-remoteSec) > tol
}

func normComparableText(s string) string {
	return download.NormalizeConflictText(s)
}

func substantiveTextChanged(localText, remoteText string) bool {
	return normComparableText(localText) != normComparableText(remoteText)
}

func metaVideoMediaID(meta library.ItemMetadata) string {
	return library.SingleVideoMediaID(meta)
}

func prepareMetaWithDerivedMediaIDs(meta library.ItemMetadata) (library.ItemMetadata, bool) {
	if !library.IsMediaIDProtectedSite(meta.Site) {
		return meta, false
	}
	cp := meta
	if len(meta.AssetIDs) > 0 {
		cp.AssetIDs = append([]string(nil), meta.AssetIDs...)
	}
	if meta.DouyinVideo != nil {
		dv := *meta.DouyinVideo
		cp.DouyinVideo = &dv
	}
	if len(meta.NotePages) > 0 {
		cp.NotePages = make([]library.NotePageRecord, len(meta.NotePages))
		for i, np := range meta.NotePages {
			if np.VideoInfo != nil {
				vi := *np.VideoInfo
				np.VideoInfo = &vi
			}
			cp.NotePages[i] = np
		}
	}
	changed, _ := library.DeriveMissingMediaIDsFromDiskIfMissing(&cp)
	return cp, changed
}

func (b *Backend) persistOfflineDerivedMediaIDs(siteID site.ID, itemKey string) {
	if b == nil || b.lib == nil || strings.TrimSpace(itemKey) == "" {
		return
	}
	fresh, ok, gErr := b.lib.GetItem(itemKey)
	if gErr != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
		return
	}
	changed, _ := library.DeriveMissingMediaIDsFromDiskIfMissing(&fresh)
	if !changed {
		return
	}
	if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr == nil && b.events != nil {
		b.events.PublishSite(EventLibraryChanged, string(siteID), itemKey)
	}
}

func douyinDetailRemoteURLs(detail *douyin.WorkDetail) []string {
	if detail == nil {
		return nil
	}
	var out []string
	out = append(out, detail.OriginalURLs...)
	if detail.Video != nil {
		out = append(out, detail.Video.URLs...)
	}
	return out
}

func douyinPageRemoteURLs(pg douyin.NotePage) []string {
	var out []string
	out = append(out, pg.ImageURLs...)
	out = append(out, pg.OriginalURLs...)
	if pg.VideoStream != nil {
		out = append(out, pg.VideoStream.URLs...)
	}
	return out
}

func xMediaItemRemoteURLs(m x.MediaItem) []string {
	var out []string
	for _, raw := range []string{m.ImageURL, m.PublicPreviewURL, m.VideoURL} {
		if u := strings.TrimSpace(raw); u != "" {
			out = append(out, u)
		}
	}
	return out
}

func serviceLocalImageDimsDiffer(meta library.ItemMetadata, relPath string, manifestW, manifestH, remoteW, remoteH int) bool {
	if remoteW <= 0 || remoteH <= 0 || strings.TrimSpace(relPath) == "" {
		return false
	}
	mf, _ := findMediaPathFile(meta.Media, relPath)
	mw := firstPositiveInt(manifestW, mf.Width)
	mh := firstPositiveInt(manifestH, mf.Height)
	dw, dh, decoded := weiboEffectiveLocalImageDims(meta.ItemDir, relPath, 0, 0)
	if !decoded {
		dw, dh = 0, 0
	}
	if mw <= 0 && mh <= 0 && dw <= 0 && dh <= 0 {
		return false
	}
	if mw > 0 && mh > 0 && mw == remoteW && mh == remoteH {
		return false
	}
	if dw > 0 && dh > 0 && dw == remoteW && dh == remoteH {
		return false
	}
	return true
}

func serviceLocalVideoDimsDiffer(meta library.ItemMetadata, vi *library.DouyinVideoInfo, fallbackW, fallbackH, remoteW, remoteH int) bool {
	if remoteW <= 0 || remoteH <= 0 {
		return false
	}
	lw, lh := 0, 0
	rel := ""
	if vi != nil {
		lw, lh = vi.Width, vi.Height
		rel = vi.File
	}
	lw = firstPositiveInt(lw, fallbackW)
	lh = firstPositiveInt(lh, fallbackH)
	if (lw <= 0 || lh <= 0) && rel != "" {
		if mf, ok := findMediaPathFile(meta.Media, rel); ok {
			lw = firstPositiveInt(lw, mf.Width)
			lh = firstPositiveInt(lh, mf.Height)
		}
	}
	if lw <= 0 || lh <= 0 {
		return false
	}
	return lw != remoteW || lh != remoteH
}

func weiboPageHasValidNonPlaceholderMedia(meta library.ItemMetadata, pg library.NotePageRecord, img weibo.ImageAsset) bool {
	if strings.TrimSpace(pg.Video) != "" || strings.TrimSpace(pg.Motion) != "" {
		return true
	}
	if strings.TrimSpace(pg.Image) == "" {
		return false
	}
	mf, _ := weiboFindMediaFileByPath(meta.Media, pg.Image)
	isGIF := pg.GIF || mf.GIF || img.Kind == weibo.MediaKindGIF
	if download.IsWeiboLocalPlaceholderImage(meta.ItemDir, pg.Image, firstNonEmpty(img.URL, mf.Source), img.Width, img.Height, isGIF) {
		return false
	}
	return true
}

// weiboPageSlotNeedsReplacingUpgrade reports whether a Weibo NotePage slot
// would replace an existing valid non-placeholder primary media file (excluding
// purely additive companions such as missing motion clip or NN_nowm).
func weiboPageSlotNeedsReplacingUpgrade(meta library.ItemMetadata, pg library.NotePageRecord, img weibo.ImageAsset, saveCover bool) bool {
	return weiboPageSlotNeedsReplacingUpgradeAt(meta, pg, img, saveCover, time.Now().UTC())
}

func weiboPageSlotNeedsReplacingUpgradeAt(meta library.ItemMetadata, pg library.NotePageRecord, img weibo.ImageAsset, saveCover bool, now time.Time) bool {
	if img.Kind == weibo.MediaKindVideo {
		if img.VideoStream != nil && pg.VideoInfo != nil {
			if up, _ := compareWeiboVideoQualityInDirAt(meta.ItemDir, pg.VideoInfo, img.VideoStream, now); up {
				return true
			}
		}
		if saveCover && strings.TrimSpace(img.URL) != "" && strings.TrimSpace(pg.Cover) != "" && meta.CacheStandardVersion < library.WeiboCacheStandardVersion {
			if covMF, hasCov := weiboFindMediaFileByPath(meta.Media, pg.Cover); hasCov {
				vidShort := 0
				if img.VideoStream != nil {
					vidShort = firstPositiveInt(img.VideoStream.ShortEdge, minPositiveIntService(img.VideoStream.Width, img.VideoStream.Height))
				}
				if vidShort == 0 && pg.VideoInfo != nil {
					vidShort = minPositiveIntService(pg.VideoInfo.Width, pg.VideoInfo.Height)
				}
				if weiboCoverNeedsV6Upgrade(meta.ItemDir, covMF, img.URL, vidShort) {
					return true
				}
			}
		}
		return false
	}
	if strings.TrimSpace(pg.Image) == "" {
		return false
	}
	mf, _ := weiboFindMediaFileByPath(meta.Media, pg.Image)
	isGIF := pg.GIF || mf.GIF || img.Kind == weibo.MediaKindGIF
	if download.IsWeiboLocalPlaceholderImage(meta.ItemDir, pg.Image, firstNonEmpty(img.URL, mf.Source), img.Width, img.Height, isGIF) {
		return false
	}
	if img.Kind == weibo.MediaKindGIF {
		isLocalGIFFile := strings.HasSuffix(strings.ToLower(strings.TrimSpace(pg.Image)), ".gif")
		hasLocalGIFVideo := strings.TrimSpace(pg.Video) != ""
		if !isLocalGIFFile && !hasLocalGIFVideo {
			remoteHasGIF := strings.HasSuffix(strings.ToLower(urlCleanPath(img.URL)), ".gif") || strings.TrimSpace(img.GIFVideoURL) != ""
			if remoteHasGIF {
				return true
			}
		}
	}
	if (img.Kind == weibo.MediaKindImage || img.Kind == weibo.MediaKindLivePhoto) && img.Width > 0 && img.Height > 0 {
		mw, mh := weiboLocalMediaDimsByPath(meta.Media, pg.Image)
		lw, lh, _ := weiboEffectiveLocalImageDims(meta.ItemDir, pg.Image, firstPositiveInt(pg.Width, mw), firstPositiveInt(pg.Height, mh))
		effLocalPixels := int64(lw) * int64(lh)
		if pg.CheckedWidth > 0 && pg.CheckedHeight > 0 &&
			!library.WeiboCheckedShouldRetry(pg.CheckedReason, pg.CheckedAt, pg.CheckedRetryCount, now) {
			if cp := int64(pg.CheckedWidth) * int64(pg.CheckedHeight); cp > effLocalPixels {
				effLocalPixels = cp
			}
		}
		if effLocalPixels > 0 && int64(img.Width)*int64(img.Height) > effLocalPixels {
			return true
		}
		if (lw == 0 || lh == 0) && meta.CacheStandardVersion < library.WeiboCacheStandardVersion {
			return true
		}
	}
	return false
}

func normalizeStoredNotePageKind(kind string, isGIF bool) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	if isGIF || k == "gif" || k == "animated_gif" {
		return "gif"
	}
	switch k {
	case "live_photo", "motion":
		return "motion"
	case "video":
		return "video"
	case "unknown":
		return "unknown"
	default:
		return "image"
	}
}

func summarizeLocalItem(meta library.ItemMetadata) string {
	switch {
	case meta.Site == "bilibili" && meta.Kind == "video":
		if len(meta.Parts) == 0 {
			return "本地已缓存投稿视频"
		}
		var labels []string
		for i, p := range meta.Parts {
			if i >= 3 {
				labels = append(labels, fmt.Sprintf("等共 %dP", len(meta.Parts)))
				break
			}
			q := firstNonEmpty(p.Video.QualityName, bilibili.QualityName(p.Video.Quality))
			labels = append(labels, fmt.Sprintf("P%02d %s", p.Page, q))
		}
		return fmt.Sprintf("共 %dP（%s）", len(meta.Parts), strings.Join(labels, "、"))

	case meta.DouyinVideo != nil && len(meta.NotePages) == 0:
		q := firstNonEmpty(meta.DouyinVideo.QualityName, meta.DouyinVideo.Gear, "视频")
		if meta.Duration > 0 {
			return fmt.Sprintf("单段视频（%s，时长 %d 秒）", q, meta.Duration)
		}
		return fmt.Sprintf("单段视频（%s）", q)

	case len(meta.NotePages) > 0:
		var imgs, motions, vids int
		for _, pg := range meta.NotePages {
			switch normalizeStoredNotePageKind(pg.Kind, pg.GIF) {
			case "motion":
				motions++
			case "video":
				vids++
			default:
				imgs++
			}
		}
		var segs []string
		if imgs > 0 {
			segs = append(segs, fmt.Sprintf("%d 张图片", imgs))
		}
		if motions > 0 {
			segs = append(segs, fmt.Sprintf("%d 张实况", motions))
		}
		if vids > 0 {
			segs = append(segs, fmt.Sprintf("%d 段视频", vids))
		}
		return fmt.Sprintf("共 %d 项媒体（%s）", len(meta.NotePages), strings.Join(segs, "、"))

	case meta.Site == "bilibili" && meta.Kind == "dynamic":
		imgs := countMediaByRole(meta.Media, "image")
		dedupVideos, _ := library.DedupeVideoRefs(meta.Videos)
		if imgs > 0 || len(dedupVideos) > 0 {
			return fmt.Sprintf("动态附件（%d 张图片、%d 个关联视频）", imgs, len(dedupVideos))
		}
		return "纯文字动态"
	}
	return "本地已缓存版本"
}

// 1. Douyin works 0-call list inspection.
func (b *Backend) inspectDouyinCachedWork(detail douyin.WorkDetail, meta library.ItemMetadata, queueOrigin, forUID, forName string) cachedInspectDecision {
	dec := b.inspectDouyinCachedWorkDeferred(detail, meta, queueOrigin, forUID, forName)
	if dec.postInspect != nil {
		dec.postInspect()
		dec.postInspect = nil
	}
	return dec
}

func (b *Backend) inspectDouyinCachedWorkDeferred(detail douyin.WorkDetail, meta library.ItemMetadata, queueOrigin, forUID, forName string) (result cachedInspectDecision) {
	if meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked := false
	defer func() {
		result.qualityChecked = qualityChecked
		result = b.finalizeVersionReleasedInspectDecision(meta, result)
		result = b.finalizeDelayedQualityRecheckDecision(meta, queueOrigin, qualityChecked, result)
	}()
	if detail.Uncacheable || detail.Kind == douyin.WorkKindUnsupported {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked = true
	var derivedChanged bool
	meta, derivedChanged = prepareMetaWithDerivedMediaIDs(meta)
	remoteKind := "video"
	if detail.Kind == douyin.WorkKindNote || len(detail.Pages) > 0 {
		remoteKind = "dynamic"
	}

	var remoteAssets []string
	singleVidDur := 0
	if remoteKind == "video" {
		if mid := douyinDetailMediaID(&detail); mid != "" {
			remoteAssets = []string{mid}
		}
		singleVidDur = detail.DurationSec
		if singleVidDur <= 0 && detail.Video != nil && detail.Video.DurationSec > 0 {
			singleVidDur = detail.Video.DurationSec
		}
	} else {
		for _, pg := range detail.Pages {
			if mid := douyinPageMediaID(pg); mid != "" {
				remoteAssets = append(remoteAssets, mid)
			}
		}
	}
	fp := download.WorkConflictFingerprint(
		"douyin",
		remoteKind,
		detail.ID,
		remoteAssets,
		0,
		len(detail.Pages),
		singleVidDur,
		detail.Desc,
	)
	originTag := firstNonEmpty(queueOrigin, "cache_queue")

	makeConflict := func(reasonKind, remoteSummary string) cachedInspectDecision {
		var via *library.ItemVia
		if meta.Via != nil {
			cp := *meta.Via
			via = &cp
		} else if normFor, err := site.NormalizeUID(site.Douyin, forUID); err == nil && detail.Author.SecUID != "" && normFor != detail.Author.SecUID {
			via = &library.ItemVia{Reason: library.ViaCollab, Site: string(site.Douyin), UID: normFor, Name: strings.TrimSpace(forName)}
		}
		dec := cachedInspectDecision{
			action: inspectConflict,
			conflict: cacheConflictRecord{
				ItemKey:           meta.ItemKey,
				Site:              "douyin",
				Kind:              meta.Kind,
				TargetID:          detail.ID,
				AuthorUID:         firstNonEmpty(detail.Author.SecUID, itemAuthorUIDString(meta)),
				AuthorName:        firstNonEmpty(detail.Author.Nickname, meta.Author.Name),
				Title:             firstNonEmpty(detail.Title, detail.Desc, meta.Title),
				Origin:            originTag,
				ReasonKind:        reasonKind,
				LocalSummary:      summarizeLocalItem(meta),
				RemoteSummary:     remoteSummary,
				RemoteFingerprint: fp,
				Via:               via,
			},
		}
		if derivedChanged && b != nil && b.lib != nil && strings.TrimSpace(meta.ItemKey) != "" {
			itemKeyCopy := meta.ItemKey
			dec.postInspect = func() {
				b.persistOfflineDerivedMediaIDs(site.Douyin, itemKeyCopy)
			}
		}
		return dec
	}

	var postInspectActions []func()
	appendPostInspect := func(fn func()) {
		if fn != nil {
			postInspectActions = append(postInspectActions, fn)
		}
	}
	withPostInspect := func(dec cachedInspectDecision) cachedInspectDecision {
		if len(postInspectActions) == 1 {
			dec.postInspect = postInspectActions[0]
		} else if len(postInspectActions) > 1 {
			fns := postInspectActions
			dec.postInspect = func() {
				for _, fn := range fns {
					fn()
				}
			}
		}
		return dec
	}

	needSupersetEnrichment := false
	isPureDeletion := false
	compareNotePages := meta.NotePages
	if hasValidLocalCache(meta) {
		if remoteKind != meta.Kind {
			remoteLabel := "视频作品"
			if remoteKind == "dynamic" {
				remoteLabel = fmt.Sprintf("图文作品（共 %d 页）", len(detail.Pages))
			}
			return makeConflict(ConflictReasonMedia, "源站作品类型已变更为"+remoteLabel)
		}
		if remoteKind == "video" {
			remoteMID := douyinDetailMediaID(&detail)
			localMID := metaVideoMediaID(meta)
			if localMID != "" && library.MediaIDsConflict("douyin", localMID, remoteMID, douyinDetailRemoteURLs(&detail)...) {
				return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站视频流标识已替换（时长 %d 秒）", detail.DurationSec))
			}
			if meta.Duration > 0 && detail.DurationSec > 0 && durationDiffExceeds(meta.Duration, detail.DurationSec) {
				return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站视频时长变更为 %d 秒", detail.DurationSec))
			}
			if substantiveTextChanged(meta.Desc, detail.Desc) {
				return makeConflict(ConflictReasonText, "源站作品文案已修改")
			}
		} else {
			if isSafeDouyinSupersetEnrichment(meta, detail) {
				needSupersetEnrichment = true
			} else if matchedIdxs, ok := matchDouyinPureDeletionService(meta, detail); ok {
				isPureDeletion = true
				compareNotePages = make([]library.NotePageRecord, len(matchedIdxs))
				for i, li := range matchedIdxs {
					compareNotePages[i] = meta.NotePages[li]
				}
			} else {
				if len(meta.NotePages) > 0 && len(detail.Pages) != len(meta.NotePages) {
					return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站图文页数变更为 %d 页", len(detail.Pages)))
				}
				for i := 0; i < len(meta.NotePages) && i < len(detail.Pages); i++ {
					localKind := normalizeStoredNotePageKind(meta.NotePages[i].Kind, meta.NotePages[i].GIF)
					remotePageKind := normalizeStoredNotePageKind(detail.Pages[i].Kind, false)
					remotePageID := douyinPageMediaID(detail.Pages[i])
					localPageID := library.NotePageMediaID(meta, i)
					if localPageID != "" && library.MediaIDsConflict("douyin", localPageID, remotePageID, douyinPageRemoteURLs(detail.Pages[i])...) {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 页媒体内容已替换", i+1))
					}
					if localKind != remotePageKind && localKind != "unknown" && remotePageKind != "unknown" {
						// Static image gaining LivePhoto motion clip on same URI is safe enrichment;
						// LivePhoto losing motion clip is degradation; video <-> image/motion is conflict.
						if (localKind == "image" && remotePageKind == "motion") || (localKind == "motion" && remotePageKind == "image") {
							continue
						}
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 页媒体类型变更为 %s", i+1, remotePageKind))
					}
				}
			}
			if substantiveTextChanged(meta.Desc, detail.Desc) {
				return makeConflict(ConflictReasonText, "源站作品文案已修改")
			}
		}
		if b.conflicts != nil && b.conflicts.hasPendingTextConflictForItem(meta.ItemKey) {
			itemKeyCopy := meta.ItemKey
			remoteLinks := extractSafeLinksFromDiffText(detail.Desc, "douyin")
			appendPostInspect(func() {
				b.reconcileLiveLegacyTextConflict(itemKeyCopy, remoteLinks)
			})
		} else if _, hadPlaceholder := library.StripSyntheticPlaceholderBody(meta); hadPlaceholder && strings.TrimSpace(detail.Desc) == "" {
			itemKeyCopy := meta.ItemKey
			appendPostInspect(func() {
				b.cleanLocalLegacyTextMetadata(string(site.Douyin), itemKeyCopy, nil)
			})
		}
	}

	// (c) Degraded / quality-downgraded remote -> keep V1 untouched.
	opts := b.currentWorkPlanOptions()
	prefCodec := resolveDouyinCodecFromOrder(opts.CodecOrder, b.preferredDouyinCodec())
	capTier := parseDouyinQualityCap(opts.VideoQuality)
	allowOriginal := capTier <= 0 || capTier >= 2160

	if remoteKind == "video" {
		if detail.Video == nil || len(detail.Video.URLs) == 0 {
			return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
		}
		if meta.DouyinVideo != nil {
			sel, _ := selectDouyinVODStream(&detail, opts.VideoQuality, prefCodec)
			if sel == nil {
				sel = detail.Video
			}
			if compareDouyinVideoResolution(meta.DouyinVideo.Width, meta.DouyinVideo.Height, meta.DouyinVideo.Gear, sel.Width, sel.Height, sel.Tier, sel.GearName) < 0 &&
				!(allowOriginal && len(detail.OriginalURLs) > 0) {
				return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
			}
		}
	} else if !needSupersetEnrichment {
		for i := 0; i < len(compareNotePages) && i < len(detail.Pages); i++ {
			if compareNotePages[i].Motion != "" && detail.Pages[i].Kind == douyin.NotePageImage {
				return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
			}
		}
	}
	_ = isPureDeletion

	// Missing local media ID guard (#295): when existing valid local media lacks a
	// verified media ID even after offline derivation, never silently replace it via
	// automatic quality upgrade; raise ConflictReasonMedia when dimensions differ or
	// an upgrade would overwrite an existing local file.
	if hasValidLocalCache(meta) && !needSupersetEnrichment && !isPureDeletion {
		if remoteKind == "video" && meta.DouyinVideo != nil && strings.TrimSpace(meta.DouyinVideo.File) != "" && metaVideoMediaID(meta) == "" {
			sel, _ := selectDouyinVODStream(&detail, opts.VideoQuality, prefCodec)
			if sel == nil {
				sel = detail.Video
			}
			if sel != nil && serviceLocalVideoDimsDiffer(meta, meta.DouyinVideo, 0, 0, sel.Width, sel.Height) {
				return makeConflict(ConflictReasonMedia, "旧清单缺少媒体标识，无法确认远端视频是否同源，已保护本地原文件")
			}
		}
		if remoteKind == "dynamic" {
			for i := 0; i < len(compareNotePages) && i < len(detail.Pages); i++ {
				lp := compareNotePages[i]
				rp := detail.Pages[i]
				if library.NotePageMediaID(meta, i) != "" {
					continue
				}
				if rp.Kind == douyin.NotePageVideo && strings.TrimSpace(lp.Video) != "" && rp.VideoStream != nil {
					if serviceLocalVideoDimsDiffer(meta, lp.VideoInfo, lp.Width, lp.Height, rp.VideoStream.Width, rp.VideoStream.Height) {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 页旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
					}
				} else if rp.Kind != douyin.NotePageVideo && strings.TrimSpace(lp.Image) != "" {
					if serviceLocalImageDimsDiffer(meta, lp.Image, lp.Width, lp.Height, rp.Width, rp.Height) {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 页旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
					}
				}
			}
		}
	}

	// (b) Safe non-destructive upgrade / enrichment / completion.
	if needSupersetEnrichment {
		return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
	}
	if library.NeedsCompletion(meta) {
		if !allMissingAreDouyinPermanent(meta.Missing, detail) {
			return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
		}
	}
	var dlCfg settings.DownloadSettings
	if b != nil && b.settings != nil {
		dlCfg = b.settings.Get().Download
	}
	localMissingMediaIDs := library.ItemHasMissingMediaIDs(meta)
	if dlCfg.SaveCover && len(detail.CoverURLs) > 0 {
		if !hasMediaRole(meta.Media, "cover") {
			return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
		}
		if coverMF, ok := findMediaRoleFile(meta.Media, "cover"); ok {
			if douyinLocalImageNeedsUpgrade(meta, coverMF, 0, 0, detail.CoverURLs, 0, 0) {
				if localMissingMediaIDs {
					return makeConflict(ConflictReasonMedia, "旧清单缺少媒体标识，无法确认是否同源，已保护本地原文件")
				}
				return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
			}
		}
	}
	now := b.currentQualityRecheckNow()
	if remoteKind == "video" && meta.DouyinVideo != nil {
		videoUnverified := strings.TrimSpace(meta.DouyinVideo.File) != "" && metaVideoMediaID(meta) == ""
		videoWantsUpgrade := false
		isOriginal := strings.EqualFold(meta.DouyinVideo.Gear, "original") || strings.Contains(meta.DouyinVideo.QualityName, "原画")
		origUnavailable := strings.EqualFold(meta.DouyinVideo.OriginalState, "unavailable")
		if allowOriginal && len(detail.OriginalURLs) > 0 && !isOriginal && (!origUnavailable || library.DouyinOriginalShouldRetry(meta.DouyinVideo, now)) {
			videoWantsUpgrade = true
		}
		if !videoWantsUpgrade {
			if sel, _ := selectDouyinVODStream(&detail, opts.VideoQuality, prefCodec); sel != nil {
				localPixels := int64(meta.DouyinVideo.Width) * int64(meta.DouyinVideo.Height)
				selPixels := int64(sel.Width) * int64(sel.Height)
				resCmp := compareDouyinVideoResolution(meta.DouyinVideo.Width, meta.DouyinVideo.Height, meta.DouyinVideo.Gear, sel.Width, sel.Height, sel.Tier, sel.GearName)
				if resCmp > 0 {
					videoWantsUpgrade = true
				}
				if !videoWantsUpgrade && !isOriginal && resCmp == 0 && localPixels > 0 && selPixels > 0 {
					if meta.DouyinVideo.FPS > 0 && sel.FPS > meta.DouyinVideo.FPS {
						videoWantsUpgrade = true
					}
					if meta.DouyinVideo.Bitrate > 0 && sel.BitRate > meta.DouyinVideo.Bitrate {
						videoWantsUpgrade = true
					}
				}
			}
		}
		if videoWantsUpgrade {
			if videoUnverified {
				return makeConflict(ConflictReasonMedia, "旧清单缺少媒体标识，无法确认远端视频是否同源，已保护本地原文件")
			}
			return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
		}
	}
	if remoteKind == "dynamic" {
		belowStd := meta.CacheStandardVersion < library.DouyinCacheStandardVersion
		for i := 0; i < len(compareNotePages) && i < len(detail.Pages); i++ {
			lp := compareNotePages[i]
			rp := detail.Pages[i]
			slotUnverified := !isPureDeletion && library.NotePageMediaID(meta, i) == "" &&
				(strings.TrimSpace(lp.Image) != "" || strings.TrimSpace(lp.Video) != "" || strings.TrimSpace(lp.Motion) != "")
			if rp.Kind == douyin.NotePageLivePhoto && strings.TrimSpace(lp.Motion) == "" {
				return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
			}
			if lp.UnknownKind != "" && !rp.UnknownKind {
				return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
			}
			// Check static image, LivePhoto still frame, or note-video cover upgrade (e.g. .webp/.heic -> .jpeg/.png).
			if rp.Kind == douyin.NotePageVideo {
				if lp.Cover != "" && len(rp.ImageURLs) > 0 {
					localMF, _ := findMediaPathFile(meta.Media, lp.Cover)
					if localMF.Path == "" {
						localMF.Path = lp.Cover
					}
					// Video-page covers use 0,0 fallback/remote dims (same as single-video
					// covers) because lp.Width/Height stores video dimensions and Douyin's
					// video slide node dimensions often reflect the video frame, not the cover.
					if douyinLocalImageNeedsUpgrade(meta, localMF, 0, 0, rp.ImageURLs, 0, 0) {
						if slotUnverified {
							return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 页旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
						}
						return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
					}
				}
			} else if lp.Image != "" && len(rp.ImageURLs) > 0 {
				localMF, _ := findMediaPathFile(meta.Media, lp.Image)
				if localMF.Path == "" {
					localMF.Path = lp.Image
				}
				if douyinLocalImageNeedsUpgrade(meta, localMF, lp.Width, lp.Height, rp.ImageURLs, rp.Width, rp.Height) {
					if slotUnverified {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 页旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
					}
					return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
				}
			}
			if (rp.Kind == douyin.NotePageVideo || rp.Kind == douyin.NotePageLivePhoto) && rp.VideoStream != nil {
				vs := rp.VideoStream
				vi := lp.VideoInfo
				pageVidWantsUpgrade := false
				if vi == nil {
					if belowStd {
						pageVidWantsUpgrade = true
					}
				} else {
					isOrig := strings.EqualFold(vi.Gear, "original") || strings.Contains(vi.QualityName, "原画")
					origUnavail := strings.EqualFold(vi.OriginalState, "unavailable")
					if allowOriginal && len(rp.OriginalURLs) > 0 && !isOrig && (!origUnavail || library.DouyinOriginalShouldRetry(vi, now)) {
						pageVidWantsUpgrade = true
					}
					if !pageVidWantsUpgrade {
						localPixels := int64(vi.Width) * int64(vi.Height)
						remotePixels := int64(vs.Width) * int64(vs.Height)
						resCmp := compareDouyinVideoResolution(vi.Width, vi.Height, vi.Gear, vs.Width, vs.Height, vs.Tier, vs.GearName)
						if resCmp > 0 {
							pageVidWantsUpgrade = true
						}
						if !pageVidWantsUpgrade && !isOrig && resCmp == 0 && localPixels > 0 && remotePixels > 0 {
							if vi.FPS > 0 && vs.FPS > vi.FPS {
								pageVidWantsUpgrade = true
							}
							if vi.Bitrate > 0 && vs.BitRate > vi.Bitrate {
								pageVidWantsUpgrade = true
							}
						}
					}
				}
				if pageVidWantsUpgrade {
					if slotUnverified {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 页旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
					}
					return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
				}
			}
		}
		if detail.Music != nil && len(detail.Music.PlayURLs) > 0 && (meta.Music == nil || strings.TrimSpace(meta.Music.File) == "") {
			return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
		}
	}

	// Tier 0 lock-free metadata backfill: AssetIDs, MediaID, real on-disk image dimensions, and DouyinCacheStandardVersion.
	needTier0 := derivedChanged || meta.NeedsMediaIDBackfill
	if len(meta.AssetIDs) == 0 && len(remoteAssets) > 0 {
		needTier0 = true
	}
	if remoteKind == "video" && meta.DouyinVideo != nil && meta.DouyinVideo.MediaID == "" && len(remoteAssets) > 0 {
		needTier0 = true
	}
	if remoteKind == "dynamic" && !isPureDeletion {
		for i := 0; i < len(meta.NotePages) && i < len(detail.Pages); i++ {
			if meta.NotePages[i].MediaID == "" && douyinPageMediaID(detail.Pages[i]) != "" {
				needTier0 = true
				break
			}
		}
	}
	if meta.Status == "complete" && len(meta.Missing) == 0 && meta.CacheStandardVersion < library.DouyinCacheStandardVersion {
		needTier0 = true
	}
	if needTier0 && b != nil && b.lib != nil && strings.TrimSpace(meta.ItemKey) != "" {
		itemKeyCopy := meta.ItemKey
		assetsCopy := append([]string(nil), remoteAssets...)
		pageMediaIDs := make([]string, len(detail.Pages))
		for i, pg := range detail.Pages {
			pageMediaIDs[i] = douyinPageMediaID(pg)
		}
		pureDelCopy := isPureDeletion
		appendPostInspect(func() {
			fresh, ok, gErr := b.lib.GetItem(itemKeyCopy)
			if gErr != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
				return
			}
			changed, _ := library.DeriveMissingMediaIDsFromDiskIfMissing(&fresh)
			if !pureDelCopy && len(fresh.AssetIDs) == 0 && len(assetsCopy) > 0 {
				fresh.AssetIDs = assetsCopy
				changed = true
			}
			if remoteKind == "video" && fresh.DouyinVideo != nil && fresh.DouyinVideo.MediaID == "" && len(assetsCopy) > 0 {
				fresh.DouyinVideo.MediaID = assetsCopy[0]
				changed = true
			}
			if remoteKind == "dynamic" && !pureDelCopy {
				for i := 0; i < len(fresh.NotePages) && i < len(pageMediaIDs); i++ {
					if fresh.NotePages[i].MediaID == "" && pageMediaIDs[i] != "" {
						fresh.NotePages[i].MediaID = pageMediaIDs[i]
						if fresh.NotePages[i].VideoInfo != nil && fresh.NotePages[i].VideoInfo.MediaID == "" {
							fresh.NotePages[i].VideoInfo.MediaID = pageMediaIDs[i]
						}
						changed = true
					}
				}
			}
			if fresh.NeedsMediaIDBackfill && !library.ItemHasMissingMediaIDs(fresh) {
				fresh.NeedsMediaIDBackfill = false
				changed = true
			}
			// Sync stale manifest image dimensions (e.g. Douyin Live Photo API-advisory
			// 1080x1920 vs real 2160x3840 still image on disk) when upgrading below v5.
			if fresh.CacheStandardVersion < library.DouyinCacheStandardVersion {
				decodedByPath := make(map[string][2]int)
				for i := range fresh.Media {
					mf := &fresh.Media[i]
					if mf.Role != "image" && mf.Role != "cover" {
						continue
					}
					if full, rErr := library.ResolveItemPath(fresh.ItemDir, mf.Path); rErr == nil {
						if dw, dh, dOK := download.DecodeImageDimensions(full); dOK {
							decodedByPath[mf.Path] = [2]int{dw, dh}
							if mf.Width != dw || mf.Height != dh {
								mf.Width = dw
								mf.Height = dh
								changed = true
							}
						}
					}
				}
				if remoteKind == "dynamic" {
					for i := range fresh.NotePages {
						pg := &fresh.NotePages[i]
						if pg.Kind == "video" || pg.Image == "" {
							continue
						}
						if dims, ok := decodedByPath[pg.Image]; ok {
							if pg.Width != dims[0] || pg.Height != dims[1] {
								pg.Width = dims[0]
								pg.Height = dims[1]
								changed = true
							}
						}
					}
				}
			}
			if fresh.Status == "complete" && len(fresh.Missing) == 0 && fresh.CacheStandardVersion < library.DouyinCacheStandardVersion {
				fresh.CacheStandardVersion = library.DouyinCacheStandardVersion
				changed = true
			}
			if !changed {
				return
			}
			if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr == nil && b.events != nil {
				b.events.PublishSite(EventLibraryChanged, string(site.Douyin), itemKeyCopy)
			}
		})
	}

	return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
}

func allMissingAreDouyinPermanent(missing []library.MissingRecord, detail douyin.WorkDetail) bool {
	if len(missing) == 0 {
		return false
	}
	for _, m := range missing {
		itemLower := strings.ToLower(strings.TrimSpace(m.Item))
		isMusic := itemLower == "music" || strings.HasPrefix(itemLower, "music.") ||
			strings.Contains(m.Reason, "配乐") || strings.Contains(m.Reason, "版权")
		if isMusic {
			if detail.Music == nil || len(detail.Music.PlayURLs) == 0 {
				continue
			}
			return false
		}
		isUnknown := (strings.HasPrefix(itemLower, "page_") && strings.HasSuffix(itemLower, ".unknown")) ||
			strings.Contains(m.Reason, "未知") || strings.Contains(m.Reason, "暂不支持")
		if isUnknown {
			stillUnknown := true
			if idx := parsePageMissingIndex(itemLower); idx >= 1 && idx <= len(detail.Pages) {
				stillUnknown = detail.Pages[idx-1].UnknownKind
			} else {
				for _, pg := range detail.Pages {
					if !pg.UnknownKind {
						stillUnknown = false
						break
					}
				}
			}
			if stillUnknown {
				continue
			}
			return false
		}
		return false
	}
	return true
}

func parsePageMissingIndex(itemLower string) int {
	if !strings.HasPrefix(itemLower, "page_") {
		return 0
	}
	rest := strings.TrimPrefix(itemLower, "page_")
	if dot := strings.IndexByte(rest, '.'); dot >= 0 {
		rest = rest[:dot]
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func hasMediaRole(media []library.MediaFile, role string) bool {
	for _, m := range media {
		if strings.EqualFold(strings.TrimSpace(m.Role), role) && strings.TrimSpace(m.Path) != "" {
			return true
		}
	}
	return false
}

func findMediaRoleFile(media []library.MediaFile, role string) (library.MediaFile, bool) {
	for _, m := range media {
		if strings.EqualFold(strings.TrimSpace(m.Role), role) && strings.TrimSpace(m.Path) != "" {
			return m, true
		}
	}
	return library.MediaFile{}, false
}

func findMediaPathFile(media []library.MediaFile, rel string) (library.MediaFile, bool) {
	for _, m := range media {
		if m.Path == rel {
			return m, true
		}
	}
	return library.MediaFile{}, false
}

// compareDouyinVideoResolution compares local vs remote Douyin video dimensions
// using douyin.ClassifyResolutionTier (preserving cinema-widescreen 1080P/4K
// tiers such as 1920x816) alongside total pixel count so degradation and upgrade
// checks match both site tiering and download.singleVideoIsDowngraded.
func compareDouyinVideoResolution(localW, localH int, localGear string, remoteW, remoteH int, remoteTier int, remoteGear string) int {
	localPixels := int64(localW) * int64(localH)
	remotePixels := int64(remoteW) * int64(remoteH)
	if localPixels <= 0 || remotePixels <= 0 {
		return 0
	}
	localTier, _ := douyin.ClassifyResolutionTier(localW, localH, localGear, 0)
	if remoteTier <= 0 {
		remoteTier, _ = douyin.ClassifyResolutionTier(remoteW, remoteH, remoteGear, 0)
	}
	if remotePixels < localPixels || (localTier > 0 && remoteTier > 0 && remoteTier < localTier) {
		return -1
	}
	if remotePixels > localPixels || (localTier > 0 && remoteTier > 0 && remoteTier > localTier) {
		return 1
	}
	return 0
}

func douyinLocalImageNeedsUpgrade(meta library.ItemMetadata, mf library.MediaFile, fallbackW, fallbackH int, remoteURLs []string, remoteW, remoteH int) bool {
	if len(remoteURLs) == 0 {
		return false
	}
	localFull := ""
	if strings.TrimSpace(meta.ItemDir) != "" && strings.TrimSpace(mf.Path) != "" {
		if full, err := library.ResolveItemPath(meta.ItemDir, mf.Path); err == nil {
			localFull = full
		}
	}
	lw, lh := mf.Width, mf.Height
	if lw <= 0 {
		lw = fallbackW
	}
	if lh <= 0 {
		lh = fallbackH
	}
	return download.ShouldUpgradeLocalImageSlot(
		localFull,
		mf.Path,
		mf.Source,
		lw,
		lh,
		remoteURLs,
		remoteW,
		remoteH,
		download.ImageSlotUpgradeOptions{
			LocalCacheStandardVersion:  meta.CacheStandardVersion,
			TargetCacheStandardVersion: library.DouyinCacheStandardVersion,
			UpgradeCandidate: func(localPath, localSource string) bool {
				return site.DouyinImageSlotHasUpgrade(localPath, localSource, remoteURLs)
			},
		},
	)
}

// 2. Weibo posts 0-call list inspection.
func (b *Backend) inspectWeiboCachedPost(post weibo.Post, meta library.ItemMetadata, queueOrigin string) cachedInspectDecision {
	dec := b.inspectWeiboCachedPostDeferred(post, meta, queueOrigin)
	if dec.postInspect != nil {
		dec.postInspect()
		dec.postInspect = nil
	}
	return dec
}

// inspectWeiboCachedPostDeferred performs the pure read-only comparison of a
// cached Weibo item while deferring any metadata write / synchronous event
// publication into dec.postInspect so callers holding cacheQueueManager.mu
// never perform disk/SQLite writes or publish events under the queue lock.
func (b *Backend) inspectWeiboCachedPostDeferred(post weibo.Post, meta library.ItemMetadata, queueOrigin string) (result cachedInspectDecision) {
	if meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked := false
	defer func() {
		result.qualityChecked = qualityChecked
		result = b.finalizeVersionReleasedInspectDecision(meta, result)
		result = b.finalizeDelayedQualityRecheckDecision(meta, queueOrigin, qualityChecked, result)
	}()
	if post.Unavailable {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	if post.Retweeted != nil && post.Retweeted.Unavailable && meta.Origin != nil && !meta.Origin.Unavailable {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	var derivedChanged bool
	meta, derivedChanged = prepareMetaWithDerivedMediaIDs(meta)

	images, singleVideo := post.EffectiveMedia()
	remoteSingleVid := singleVideo != nil && len(images) == 0
	postAbbrev := post.MediaIncomplete || post.OriginIncomplete || (post.Retweeted != nil && post.Retweeted.MediaIncomplete)
	legacyListVideo := remoteSingleVid && singleVideo != nil && singleVideo.LegacyFallback && !singleVideo.TVComponentChecked
	qualityChecked = !postAbbrev && !legacyListVideo
	var remoteAssets []string
	fpKind := "dynamic"
	fpPages := len(images)
	fpVidDur := 0
	if remoteSingleVid {
		fpKind = "video"
		fpPages = 0
		fpVidDur = singleVideo.DurationSec
		if oid := library.SanitizeMediaToken(singleVideo.ObjectID); oid != "" {
			remoteAssets = []string{oid}
		}
	} else {
		for _, img := range images {
			if mid := weiboImageMediaID(img); mid != "" {
				remoteAssets = append(remoteAssets, mid)
			}
		}
	}
	fp := download.WorkConflictFingerprint(
		"weibo",
		fpKind,
		post.Mid,
		remoteAssets,
		max(0, post.EditCount),
		fpPages,
		fpVidDur,
		post.Text,
	)
	originTag := firstNonEmpty(queueOrigin, "cache_queue")

	makeConflict := func(reasonKind, remoteSummary string) cachedInspectDecision {
		var via *library.ItemVia
		if meta.Via != nil {
			cp := *meta.Via
			via = &cp
		}
		dec := cachedInspectDecision{
			action: inspectConflict,
			conflict: cacheConflictRecord{
				ItemKey:           meta.ItemKey,
				Site:              "weibo",
				Kind:              meta.Kind,
				TargetID:          post.Mid,
				AuthorUID:         firstNonEmpty(post.Author.UID, itemAuthorUIDString(meta)),
				AuthorName:        firstNonEmpty(post.Author.ScreenName, meta.Author.Name),
				Title:             firstNonEmpty(trimQueueSummaryTitle(post.Text), meta.Title, post.Mid),
				Origin:            originTag,
				ReasonKind:        reasonKind,
				LocalSummary:      summarizeLocalItem(meta),
				RemoteSummary:     remoteSummary,
				RemoteFingerprint: fp,
				Via:               via,
			},
		}
		if derivedChanged && b != nil && b.lib != nil && strings.TrimSpace(meta.ItemKey) != "" {
			itemKeyCopy := meta.ItemKey
			dec.postInspect = func() {
				b.persistOfflineDerivedMediaIDs(site.Weibo, itemKeyCopy)
			}
		}
		return dec
	}

	var postInspectActions []func()
	appendPostInspect := func(fn func()) {
		if fn != nil {
			postInspectActions = append(postInspectActions, fn)
		}
	}
	withPostInspect := func(dec cachedInspectDecision) cachedInspectDecision {
		if len(postInspectActions) == 1 {
			dec.postInspect = postInspectActions[0]
		} else if len(postInspectActions) > 1 {
			fns := postInspectActions
			dec.postInspect = func() {
				for _, fn := range fns {
					fn()
				}
			}
		}
		return dec
	}

	localSingleVid := meta.DouyinVideo != nil && len(meta.NotePages) == 0
	localPages := len(meta.NotePages)
	mediaAbbreviated := post.MediaIncomplete || post.OriginIncomplete || (post.Retweeted != nil && post.Retweeted.MediaIncomplete)
	removeWM := b.weiboRemoveWatermarkEnabled()
	needSupersetEnrichment := false
	isPureDeletion := false
	compareMeta := meta

	if hasValidLocalCache(meta) {
		if !mediaAbbreviated {
			if isSafeWeiboSupersetEnrichment(meta, post, images, singleVideo, remoteSingleVid) {
				needSupersetEnrichment = true
			} else if matchedIdxs, ok := matchWeiboPureDeletionService(meta, images, singleVideo, remoteSingleVid); ok {
				isPureDeletion = true
				if !remoteSingleVid {
					aligned := make([]library.NotePageRecord, len(matchedIdxs))
					for i, li := range matchedIdxs {
						aligned[i] = meta.NotePages[li]
					}
					compareMeta.NotePages = aligned
				} else if len(matchedIdxs) == 1 && meta.NotePages[matchedIdxs[0]].VideoInfo != nil {
					cp := *meta.NotePages[matchedIdxs[0]].VideoInfo
					compareMeta.DouyinVideo = &cp
					compareMeta.NotePages = nil
				}
			} else {
				if remoteSingleVid != localSingleVid {
					return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站媒体结构已变更（图片 %d 项，单视频 %v）", len(images), remoteSingleVid))
				}
				if len(images) != localPages {
					return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站媒体数量变更为 %d 项", len(images)))
				}
				if remoteSingleVid {
					remoteOID := library.SanitizeMediaToken(singleVideo.ObjectID)
					localOID := metaVideoMediaID(meta)
					if localOID != "" && library.MediaIDsConflict("weibo", localOID, remoteOID) {
						return makeConflict(ConflictReasonMedia, "源站微博视频对象已替换")
					}
					if meta.Duration > 0 && singleVideo.DurationSec > 0 && durationDiffExceeds(meta.Duration, singleVideo.DurationSec) {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站微博视频时长变更为 %d 秒", singleVideo.DurationSec))
					}
				}
				for i := 0; i < localPages && i < len(images); i++ {
					remoteID := weiboImageMediaID(images[i])
					localID := library.NotePageMediaID(meta, i)
					if localID != "" && library.MediaIDsConflict("weibo", localID, remoteID, images[i].URL) {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 项微博媒体已替换", i+1))
					}
					localIsVid := normalizeStoredNotePageKind(meta.NotePages[i].Kind, meta.NotePages[i].GIF) == "video"
					remoteIsVid := images[i].Kind == weibo.MediaKindVideo
					if localIsVid != remoteIsVid {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 项微博媒体类型已变更", i+1))
					}
				}
				if post.EditCount > 0 && meta.EditCount == 0 && library.ItemHasMissingMediaIDs(meta) {
					return makeConflict(ConflictReasonMedia, fmt.Sprintf("旧清单缺少媒体标识且源站微博已编辑（第 %d 次编辑），无法确认是否同源", post.EditCount))
				}
			}
		}

		localBody := library.EffectiveBodyText(meta)
		fullRemoteTextAvailable := !post.IsLongText || post.LongTextFetched
		editAdvanced := post.EditCount > 0 && meta.EditCount > 0 && post.EditCount > meta.EditCount
		editCountIncreased := post.EditCount > 0 && post.EditCount > meta.EditCount
		if editAdvanced && !(fullRemoteTextAvailable && !substantiveTextChanged(localBody, post.Text) && (needSupersetEnrichment || isPureDeletion)) {
			return makeConflict(ConflictReasonText, fmt.Sprintf("源站微博已重新编辑（第 %d 次编辑）", post.EditCount))
		}
		if fullRemoteTextAvailable && substantiveTextChanged(localBody, post.Text) {
			allowPrefixExpansion := !editCountIncreased || post.IsLongText
			isLongTextExpansion := allowPrefixExpansion && weiboTextLooksTruncated(localBody, post.Text, true)
			isRemotePrefixOfLocal := allowPrefixExpansion && download.LooksLikeTruncatedTextPrefix(post.Text, localBody)
			if !isLongTextExpansion && !isRemotePrefixOfLocal {
				if post.EditCount > 0 {
					return makeConflict(ConflictReasonText, fmt.Sprintf("源站微博正文已编辑（第 %d 次编辑）", post.EditCount))
				}
				return makeConflict(ConflictReasonText, "源站微博正文内容已修改")
			}
		}
		if fullRemoteTextAvailable && !substantiveTextChanged(localBody, post.Text) {
			remoteLinks := MapSiteTextLinks(post.Links)
			hasPendingTextConflict := b.conflicts != nil && b.conflicts.hasPendingTextConflictForItem(meta.ItemKey)
			if cleanedMeta, hadLegacy := cleanLegacyTextInItem(meta, remoteLinks); hadLegacy {
				itemKeyCopy := meta.ItemKey
				linksCopy := append([]TextLinkDTO(nil), remoteLinks...)
				meta = cleanedMeta
				appendPostInspect(func() {
					if hasPendingTextConflict {
						_, _ = b.reconcileLiveLegacyTextConflict(itemKeyCopy, linksCopy)
						return
					}
					b.cleanLocalLegacyTextMetadata(string(site.Weibo), itemKeyCopy, linksCopy)
				})
			} else if hasPendingTextConflict {
				itemKeyCopy := meta.ItemKey
				linksCopy := append([]TextLinkDTO(nil), remoteLinks...)
				appendPostInspect(func() {
					b.reconcileLiveLegacyTextConflict(itemKeyCopy, linksCopy)
				})
			}
		}
	}

	// If list payload is abbreviated (MediaIncomplete / OriginIncomplete), never
	// raise false ConflictReasonMedia; route to enqueue (which triggers GetPost +
	// replace.go tripwire) when upgrade/backfill is needed, else skip.
	if mediaAbbreviated {
		needCompletion := library.NeedsCompletion(meta) && !allMissingAreWeiboUnavailable(meta.Missing)
		needNoWM := removeWM && library.WeiboNeedsNoWMBackfill(meta, true)
		needEditHist := post.EditCount > 0 && len(meta.EditHistory) == 0 && meta.CacheStandardVersion < library.WeiboCacheStandardVersion
		needLongText := post.IsLongText && weiboTextLooksTruncated(firstNonEmpty(meta.Text, meta.Desc), post.Text, post.LongTextFetched)
		if needCompletion || needNoWM || needEditHist || needLongText || weiboHasPlaceholderGIFOnDisk(meta) || meta.CacheStandardVersion < library.WeiboCacheStandardVersion {
			return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
		}
		return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
	}

	saveCover := b == nil || b.settings == nil || b.GetSettings().Download.SaveCover
	now := b.currentQualityRecheckNow()

	// (c) Degraded / downgraded checks.
	if remoteSingleVid {
		// WB-4: List-cache (mymblog) LegacyFallback video has NOT run /tv/api/component.
		// Never treat it as a downgrade or stamp v6 over it; enqueue so GetPost resolves real HD streams.
		if singleVideo.LegacyFallback && !singleVideo.TVComponentChecked {
			if meta.CacheStandardVersion < library.WeiboCacheStandardVersion ||
				compareMeta.DouyinVideo == nil ||
				(library.NeedsCompletion(meta) && !allMissingAreWeiboUnavailable(meta.Missing)) ||
				weiboHasPlaceholderGIFOnDisk(meta) {
				return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
			}
			return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
		}
		if singleVideo.Selected == nil || strings.TrimSpace(singleVideo.Selected.URL) == "" {
			return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
		}
		if compareMeta.DouyinVideo != nil {
			if _, downgraded := compareWeiboVideoQualityInDirAt(compareMeta.ItemDir, compareMeta.DouyinVideo, singleVideo.Selected, now); downgraded {
				return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
			}
		}
	}

	// Missing local media ID guard (#295): when existing valid non-placeholder local
	// media lacks a verified media ID even after offline derivation, never silently
	// replace it via automatic quality upgrade; raise ConflictReasonMedia when dims
	// differ or an upgrade would replace an existing local media file.
	if hasValidLocalCache(meta) && !needSupersetEnrichment && !isPureDeletion {
		if remoteSingleVid && singleVideo != nil && compareMeta.DouyinVideo != nil && strings.TrimSpace(compareMeta.DouyinVideo.File) != "" && metaVideoMediaID(compareMeta) == "" {
			if singleVideo.Selected != nil && serviceLocalVideoDimsDiffer(compareMeta, compareMeta.DouyinVideo, 0, 0, singleVideo.Selected.Width, singleVideo.Selected.Height) {
				return makeConflict(ConflictReasonMedia, "旧清单缺少媒体标识，无法确认微博视频是否同源，已保护本地原文件")
			}
		}
		if !remoteSingleVid {
			for i := 0; i < len(compareMeta.NotePages) && i < len(images); i++ {
				pg := compareMeta.NotePages[i]
				img := images[i]
				if library.NotePageMediaID(compareMeta, i) != "" {
					continue
				}
				if !weiboPageHasValidNonPlaceholderMedia(compareMeta, pg, img) {
					continue
				}
				if img.Kind == weibo.MediaKindVideo && strings.TrimSpace(pg.Video) != "" && img.VideoStream != nil {
					if serviceLocalVideoDimsDiffer(compareMeta, pg.VideoInfo, pg.Width, pg.Height, img.VideoStream.Width, img.VideoStream.Height) {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 项旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
					}
				} else if img.Kind != weibo.MediaKindVideo && strings.TrimSpace(pg.Image) != "" {
					if serviceLocalImageDimsDiffer(compareMeta, pg.Image, pg.Width, pg.Height, img.Width, img.Height) {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 项旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
					}
				}
				if weiboPageSlotNeedsReplacingUpgradeAt(compareMeta, pg, img, saveCover, now) {
					return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 项旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
				}
			}
		}
	}

	// (b) Safe upgrade / completion.
	if needSupersetEnrichment {
		return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
	}
	if library.NeedsCompletion(meta) {
		// Avoid re-downloading when every missing item is a permanently unavailable Sina placeholder GIF and media IDs are unchanged.
		if !allMissingAreWeiboUnavailable(meta.Missing) {
			return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
		}
	}
	needQualityUpgrade, needGIFFlagTier0 := weiboInspectNeedsQualityUpgradeAt(compareMeta, post, images, singleVideo, remoteSingleVid, saveCover, now)
	if needQualityUpgrade {
		if remoteSingleVid && !isPureDeletion && compareMeta.DouyinVideo != nil &&
			strings.TrimSpace(compareMeta.DouyinVideo.File) != "" && metaVideoMediaID(compareMeta) == "" &&
			!weiboHasPlaceholderGIFOnDisk(compareMeta) {
			return makeConflict(ConflictReasonMedia, "旧清单缺少媒体标识，无法确认微博视频是否同源，已保护本地原文件")
		}
		return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
	}
	if localBody := strings.TrimSpace(firstNonEmpty(meta.Text, meta.Desc)); localBody != "" {
		if (post.IsLongText && weiboTextLooksTruncated(localBody, post.Text, post.LongTextFetched)) ||
			(!post.IsLongText && weiboTextLooksTruncated(localBody, post.Text, true)) {
			return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
		}
	}
	if removeWM && library.WeiboNeedsNoWMBackfill(compareMeta, true) && weiboImagesHaveWatermarkFreeCandidate(images, compareMeta) {
		return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
	}
	// DEC-094 / DEC-096: Backfill EditHistory once for edited posts below WeiboCacheStandardVersion.
	if post.EditCount > 0 && len(meta.EditHistory) == 0 && meta.CacheStandardVersion < library.WeiboCacheStandardVersion {
		return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
	}

	// Tier 0 lock-free metadata backfill: structured Links / Origin.Links, EditCount sync,
	// MediaID/AssetIDs backfill (#295), GIF:true flag repair on valid non-placeholder
	// local .gif slots, disk media metric sync, and uniform WeiboCacheStandardVersion (v6).
	remoteItemLinks := siteLinksToLibraryLinks(post.Links)
	var remoteOrigLinks []library.ItemLink
	if post.Retweeted != nil && len(post.Retweeted.Links) > 0 {
		remoteOrigLinks = siteLinksToLibraryLinks(post.Retweeted.Links)
	}
	needMediaIDTier0 := derivedChanged || ((meta.NeedsMediaIDBackfill || library.ItemHasMissingMediaIDs(meta)) && len(remoteAssets) > 0)
	if !isPureDeletion {
		if remoteSingleVid && meta.DouyinVideo != nil && meta.DouyinVideo.MediaID == "" && len(remoteAssets) > 0 {
			needMediaIDTier0 = true
		}
		if !remoteSingleVid {
			for i := 0; i < len(meta.NotePages) && i < len(images); i++ {
				if meta.NotePages[i].MediaID == "" && weiboImageMediaID(images[i]) != "" {
					needMediaIDTier0 = true
					break
				}
			}
		}
	}
	needTier0 := (len(meta.Links) == 0 && len(remoteItemLinks) > 0) ||
		(meta.Origin != nil && len(meta.Origin.Links) == 0 && len(remoteOrigLinks) > 0) ||
		(post.EditCount > 0 && meta.EditCount == 0) ||
		needGIFFlagTier0 ||
		needMediaIDTier0 ||
		weiboCanStampV4Tier0(meta, removeWM, post.EditCount)
	if needTier0 && b != nil && b.lib != nil && strings.TrimSpace(meta.ItemKey) != "" {
		itemKeyCopy := meta.ItemKey
		editCountCopy := post.EditCount
		assetsCopy := append([]string(nil), remoteAssets...)
		pageMediaIDs := make([]string, len(images))
		for i, img := range images {
			pageMediaIDs[i] = weiboImageMediaID(img)
		}
		pureDelCopy := isPureDeletion
		appendPostInspect(func() {
			fresh, ok, gErr := b.lib.GetItem(itemKeyCopy)
			if gErr != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
				return
			}
			changed, _ := library.DeriveMissingMediaIDsFromDiskIfMissing(&fresh)
			if !pureDelCopy {
				if len(fresh.AssetIDs) == 0 && len(assetsCopy) > 0 {
					fresh.AssetIDs = assetsCopy
					changed = true
				}
				if remoteSingleVid && fresh.DouyinVideo != nil && fresh.DouyinVideo.MediaID == "" && len(assetsCopy) > 0 {
					fresh.DouyinVideo.MediaID = assetsCopy[0]
					changed = true
				}
				if !remoteSingleVid {
					for i := 0; i < len(fresh.NotePages) && i < len(pageMediaIDs); i++ {
						if fresh.NotePages[i].MediaID == "" && pageMediaIDs[i] != "" {
							fresh.NotePages[i].MediaID = pageMediaIDs[i]
							if fresh.NotePages[i].VideoInfo != nil && fresh.NotePages[i].VideoInfo.MediaID == "" {
								fresh.NotePages[i].VideoInfo.MediaID = pageMediaIDs[i]
							}
							changed = true
						}
					}
				}
			}
			if fresh.NeedsMediaIDBackfill && !library.ItemHasMissingMediaIDs(fresh) {
				fresh.NeedsMediaIDBackfill = false
				changed = true
			}
			if len(fresh.Links) == 0 && len(remoteItemLinks) > 0 {
				fresh.Links = append([]library.ItemLink(nil), remoteItemLinks...)
				changed = true
			}
			if fresh.Origin != nil && len(fresh.Origin.Links) == 0 && len(remoteOrigLinks) > 0 {
				fresh.Origin.Links = append([]library.ItemLink(nil), remoteOrigLinks...)
				changed = true
			}
			if editCountCopy > 0 && fresh.EditCount == 0 {
				fresh.EditCount = editCountCopy
				changed = true
			}
			if repairWeiboGIFFlagsInMeta(&fresh) {
				changed = true
			}
			if syncWeiboLocalMediaMetricsInMeta(&fresh) {
				changed = true
			}
			if weiboCanStampV4Tier0(fresh, removeWM, editCountCopy) {
				stampWeiboStandardAndNoWMState(&fresh)
				changed = true
			}
			if !changed {
				return
			}
			if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr == nil && b.events != nil {
				b.events.PublishSite(EventLibraryChanged, string(site.Weibo), itemKeyCopy)
			}
		})
	}

	return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
}

func weiboNormalizedResolutionTier(w, h int) int {
	if w <= 0 || h <= 0 {
		return 0
	}
	shortEdge, longEdge := w, h
	if h < w {
		shortEdge, longEdge = h, w
	}
	switch {
	case shortEdge >= 2100 || (longEdge >= 3800 && shortEdge >= 1500):
		return 2160
	case shortEdge >= 1400 || (longEdge >= 2560 && shortEdge >= 1050):
		return 1440
	case shortEdge >= 1000 || (longEdge >= 1900 && shortEdge >= 720):
		return 1080
	case shortEdge >= 700 || (longEdge >= 1260 && shortEdge >= 480):
		return 720
	case shortEdge >= 460 || (longEdge >= 840 && shortEdge >= 320):
		return 480
	case shortEdge >= 320 || (longEdge >= 620 && shortEdge >= 240):
		return 360
	default:
		return shortEdge
	}
}

func weiboVideoLabelResolutionTier(labels ...string) int {
	best := 0
	for _, raw := range labels {
		lower := strings.ToLower(strings.TrimSpace(raw))
		if lower == "" {
			continue
		}
		tier := 0
		switch {
		case strings.Contains(lower, "4k") || strings.Contains(lower, "2160"):
			tier = 2160
		case strings.Contains(lower, "2k") || strings.Contains(lower, "1440"):
			tier = 1440
		case strings.Contains(lower, "1080") || strings.Contains(lower, "原画") || strings.Contains(lower, "蓝光") || strings.Contains(lower, "fhd"):
			tier = 1080
		case strings.Contains(lower, "720") || strings.Contains(lower, "_hd") || strings.Contains(lower, "超清") || strings.Contains(lower, "高清"):
			tier = 720
		case strings.Contains(lower, "480") || strings.Contains(lower, "_sd") || strings.Contains(lower, "标清"):
			tier = 480
		case strings.Contains(lower, "360") || strings.Contains(lower, "_ld") || strings.Contains(lower, "流畅"):
			tier = 360
		}
		if tier > best {
			best = tier
		}
	}
	return best
}

func compareWeiboVideoQuality(local *library.DouyinVideoInfo, remote *weibo.VideoStream) (upgraded bool, downgraded bool) {
	return compareWeiboVideoQualityInDirAt("", local, remote, time.Now().UTC())
}

func compareWeiboVideoQualityInDir(itemDir string, local *library.DouyinVideoInfo, remote *weibo.VideoStream) (upgraded bool, downgraded bool) {
	return compareWeiboVideoQualityInDirAt(itemDir, local, remote, time.Now().UTC())
}

func compareWeiboVideoQualityInDirAt(itemDir string, local *library.DouyinVideoInfo, remote *weibo.VideoStream, now time.Time) (upgraded bool, downgraded bool) {
	if local == nil || remote == nil {
		return false, false
	}
	eff, _, _ := download.ProbeWeiboLocalVideoInfo(itemDir, *local)
	ceil := download.WeiboVideoInfoWithCheckedCeilingAt(eff, now)

	effTier := firstPositiveInt(weiboNormalizedResolutionTier(eff.Width, eff.Height), weiboVideoLabelResolutionTier(eff.QualityName, eff.Gear))
	remoteTier := firstPositiveInt(remote.ShortEdge, weiboNormalizedResolutionTier(remote.Width, remote.Height), weiboVideoLabelResolutionTier(remote.QualityLabel, remote.Label))
	effDR := download.VideoDynamicRangeRank(eff.DynamicRange, eff.Gear, eff.QualityName)
	remDR := download.VideoDynamicRangeRank(remote.DynamicRange, remote.QualityLabel, remote.Label)

	// 1. Downgrade check strictly against actual on-disk metrics (eff).
	resCompared := 0 // -1 remote lower, 0 equal, +1 remote higher
	if eff.Width > 0 && eff.Height > 0 && remote.Width > 0 && remote.Height > 0 {
		lp := int64(eff.Width) * int64(eff.Height)
		rp := int64(remote.Width) * int64(remote.Height)
		if rp < lp {
			return false, true
		}
		if rp > lp {
			resCompared = 1
		}
	} else if effTier > 0 && remoteTier > 0 {
		if remoteTier < effTier {
			return false, true
		}
		if remoteTier > effTier {
			resCompared = 1
		}
	}
	if resCompared == 0 {
		if remDR < effDR {
			return false, true
		}
		if remDR == effDR {
			if eff.FPS > 0 && remote.FPS > 0 && remote.FPS < eff.FPS {
				return false, true
			}
			if (eff.FPS == 0 || remote.FPS == 0 || remote.FPS == eff.FPS) &&
				eff.Bitrate > 0 && remote.Bitrate > 0 && remote.Bitrate*100 < eff.Bitrate*95 {
				return false, true
			}
		}
	}

	// 2. Upgrade check against anti-loop checked ceiling (ceil).
	sameResUpgrades := func() bool {
		ceilDR := download.VideoDynamicRangeRank(ceil.DynamicRange, ceil.Gear, ceil.QualityName)
		if remDR > ceilDR {
			return true
		}
		if remDR < ceilDR {
			return false
		}
		if remote.FPS > 0 && (ceil.FPS == 0 || remote.FPS > ceil.FPS) {
			return true
		}
		if ceil.FPS > 0 && remote.FPS > 0 && remote.FPS < ceil.FPS {
			return false
		}
		if remote.Bitrate > 0 && (ceil.Bitrate == 0 || remote.Bitrate*100 > ceil.Bitrate*105) {
			return true
		}
		return false
	}

	if ceil.Width > 0 && ceil.Height > 0 && remote.Width > 0 && remote.Height > 0 {
		lp := int64(ceil.Width) * int64(ceil.Height)
		rp := int64(remote.Width) * int64(remote.Height)
		if rp > lp {
			return true, false
		}
		if rp < lp {
			return false, false
		}
		return sameResUpgrades(), false
	}
	ceilTier := firstPositiveInt(weiboNormalizedResolutionTier(ceil.Width, ceil.Height), weiboVideoLabelResolutionTier(ceil.QualityName, ceil.Gear))
	if ceilTier > 0 && remoteTier > 0 {
		if remoteTier > ceilTier {
			return true, false
		}
		if remoteTier < ceilTier {
			return false, false
		}
		return sameResUpgrades(), false
	}
	if ceil.Width == 0 || ceil.Height == 0 {
		return sameResUpgrades(), false
	}
	return false, false
}

func weiboLocalMediaDimsByPath(media []library.MediaFile, relPath string) (int, int) {
	for _, mf := range media {
		if mf.Path == relPath {
			return mf.Width, mf.Height
		}
	}
	return 0, 0
}

func weiboFindMediaFileByPath(media []library.MediaFile, relPath string) (library.MediaFile, bool) {
	for _, mf := range media {
		if mf.Path == relPath {
			return mf, true
		}
	}
	return library.MediaFile{}, false
}

func weiboFindMediaFileByRole(media []library.MediaFile, role string) (library.MediaFile, bool) {
	for _, mf := range media {
		if mf.Role == role {
			return mf, true
		}
	}
	return library.MediaFile{}, false
}

// verifiedItemDirCache validates an item directory lazily at most once per item
// via library.ValidateItemDirRead (3s ancestor cache strictly above itemDir,
// fresh check on itemDir itself) so multi-image read-only inspections execute
// O(items) directory-link checks instead of O(images * path_depth).
type verifiedItemDirCache struct {
	rawDir   string
	checked  bool
	verified string
	err      error
}

func (c *verifiedItemDirCache) ensureVerified() (string, error) {
	if c == nil || strings.TrimSpace(c.rawDir) == "" {
		return "", fmt.Errorf("library: empty item directory")
	}
	if !c.checked {
		c.checked = true
		c.verified, c.err = library.ValidateItemDirRead(c.rawDir)
	}
	return c.verified, c.err
}

func (c *verifiedItemDirCache) resolveRead(relPath string) (string, error) {
	verified, err := c.ensureVerified()
	if err != nil {
		return "", err
	}
	return library.ResolveVerifiedItemPathRead(verified, relPath)
}

func weiboEffectiveLocalImageDims(itemDir, relPath string, manifestW, manifestH int) (w, h int, decoded bool) {
	if strings.TrimSpace(itemDir) != "" && strings.TrimSpace(relPath) != "" {
		if full, err := library.ResolveItemPathRead(itemDir, relPath); err == nil {
			if dw, dh, ok := download.DecodeImageDimensions(full); ok {
				return dw, dh, true
			}
		}
	}
	return manifestW, manifestH, false
}

func weiboEffectiveLocalImageDimsWithDir(dirCache *verifiedItemDirCache, relPath string, manifestW, manifestH int) (w, h int, decoded bool) {
	if dirCache != nil && strings.TrimSpace(relPath) != "" {
		if full, err := dirCache.resolveRead(relPath); err == nil {
			if dw, dh, ok := download.DecodeImageDimensions(full); ok {
				return dw, dh, true
			}
		}
	}
	return manifestW, manifestH, false
}

func weiboRelPathIsGIF(relPath string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(relPath)), ".gif")
}

func weiboSlotUnavailableInMissing(missing []library.MissingRecord, slotItem string) bool {
	want := strings.ToLower(strings.TrimSpace(slotItem))
	if want == "" || len(missing) == 0 {
		return false
	}
	for _, m := range missing {
		if strings.ToLower(strings.TrimSpace(m.Item)) == want &&
			strings.Contains(m.Reason, download.WeiboImageUnavailableReason) {
			return true
		}
	}
	return false
}

func weiboMediaSlotMissingKey(role, relPath string) string {
	clean := strings.ToLower(strings.TrimSpace(filepath.ToSlash(relPath)))
	if role == "cover" {
		if strings.HasPrefix(clean, "images/") {
			if idx, ok := parseLeadingPositiveDecimal(strings.TrimPrefix(clean, "images/")); ok {
				return fmt.Sprintf("page_%02d.cover", idx)
			}
		}
		return "cover"
	}
	if role == "image" && strings.HasPrefix(clean, "images/") {
		if idx, ok := parseLeadingPositiveDecimal(strings.TrimPrefix(clean, "images/")); ok {
			return fmt.Sprintf("page_%02d", idx)
		}
	}
	return ""
}

func parseLeadingPositiveDecimal(s string) (int, bool) {
	n := 0
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
		digits++
		if digits > 6 {
			return 0, false
		}
	}
	return n, digits > 0 && n > 0
}

func weiboHasPlaceholderGIFOnDisk(meta library.ItemMetadata) bool {
	dirCache := verifiedItemDirCache{rawDir: meta.ItemDir}
	return weiboHasPlaceholderGIFOnDiskWithDir(meta, &dirCache)
}

func weiboHasPlaceholderGIFOnDiskWithDir(meta library.ItemMetadata, dirCache *verifiedItemDirCache) bool {
	if dirCache == nil || strings.TrimSpace(meta.ItemDir) == "" {
		return false
	}
	type gifCheckKey struct {
		rel   string
		src   string
		w, h  int
		isGIF bool
	}
	var checked map[gifCheckKey]bool
	checkGIF := func(rel, src string, w, h int, isGIF bool) bool {
		if !weiboRelPathIsGIF(rel) {
			return false
		}
		k := gifCheckKey{rel: rel, src: src, w: w, h: h, isGIF: isGIF}
		if checked != nil && checked[k] {
			return false
		}
		verified, err := dirCache.ensureVerified()
		if err != nil {
			return false
		}
		if checked == nil {
			checked = make(map[gifCheckKey]bool, 4)
		}
		checked[k] = true
		return download.IsWeiboLocalPlaceholderImageInVerifiedDir(verified, rel, src, w, h, isGIF)
	}
	mediaByPath := make(map[string]library.MediaFile, len(meta.Media))
	for _, mf := range meta.Media {
		if mf.Path != "" {
			mediaByPath[mf.Path] = mf
		}
		if mf.Role == "image" || mf.Role == "cover" {
			if slotKey := weiboMediaSlotMissingKey(mf.Role, mf.Path); slotKey != "" && weiboSlotUnavailableInMissing(meta.Missing, slotKey) {
				continue
			}
			if checkGIF(mf.Path, mf.Source, mf.Width, mf.Height, mf.GIF) {
				return true
			}
		}
	}
	for i, pg := range meta.NotePages {
		idx := pg.Index
		if idx <= 0 {
			idx = i + 1
		}
		if pg.Image != "" && !weiboSlotUnavailableInMissing(meta.Missing, fmt.Sprintf("page_%02d", idx)) {
			mf := mediaByPath[pg.Image]
			if checkGIF(pg.Image, mf.Source, firstPositiveInt(mf.Width, pg.Width), firstPositiveInt(mf.Height, pg.Height), pg.GIF || mf.GIF) {
				return true
			}
		}
		if pg.Cover != "" && !weiboSlotUnavailableInMissing(meta.Missing, fmt.Sprintf("page_%02d.cover", idx)) {
			mf := mediaByPath[pg.Cover]
			if checkGIF(pg.Cover, mf.Source, mf.Width, mf.Height, false) {
				return true
			}
		}
	}
	return false
}

func weiboSamePrimaryCoverURL(localSource, remoteURL string) bool {
	ls := strings.TrimSpace(localSource)
	rs := strings.TrimSpace(remoteURL)
	if ls == "" || rs == "" {
		return false
	}
	stripQuery := func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return raw
		}
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	}
	return stripQuery(ls) == stripQuery(rs)
}

func weiboURLPathLooksCompressed(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if !site.MatchDomainSuffix(host, []string{"sinaimg.cn"}) && !site.IsLoopbackHost(host) {
		return false
	}
	segs := site.SplitCleanPath(u.Path)
	if len(segs) < 2 {
		return false
	}
	seg := strings.ToLower(segs[0])
	if strings.HasPrefix(seg, "crop.") {
		return true
	}
	switch seg {
	case "thumbnail", "thumb150", "thumb180", "thumb300",
		"wap180", "wap360", "wap720",
		"bmiddle", "orj360", "orj480", "orj960", "orj1080",
		"mw600", "mw690", "mw1024",
		"small", "square":
		return true
	default:
		return false
	}
}

func weiboCoverNeedsV6Upgrade(itemDir string, covMF library.MediaFile, remoteCoverURL string, videoShortEdge int) bool {
	if strings.TrimSpace(remoteCoverURL) == "" {
		return false
	}
	if weiboSamePrimaryCoverURL(covMF.Source, remoteCoverURL) {
		return false
	}
	if weiboURLPathLooksCompressed(covMF.Source) {
		return true
	}
	cw, ch, decoded := weiboEffectiveLocalImageDims(itemDir, covMF.Path, covMF.Width, covMF.Height)
	if !decoded || cw <= 0 || ch <= 0 {
		return true
	}
	coverShort := cw
	if ch < coverShort {
		coverShort = ch
	}
	if coverShort <= 480 {
		return true
	}
	if videoShortEdge > 0 && coverShort < videoShortEdge {
		return true
	}
	return false
}

func weiboRemoteCardCoverURL(post weibo.Post) string {
	if post.Card != nil && strings.TrimSpace(post.Card.CoverURL) != "" {
		return strings.TrimSpace(post.Card.CoverURL)
	}
	if post.Retweeted != nil && post.Retweeted.Card != nil && strings.TrimSpace(post.Retweeted.Card.CoverURL) != "" {
		return strings.TrimSpace(post.Retweeted.Card.CoverURL)
	}
	return ""
}

func weiboInspectNeedsQualityUpgrade(
	meta library.ItemMetadata,
	post weibo.Post,
	images []weibo.ImageAsset,
	singleVideo *weibo.VideoAsset,
	remoteSingleVid bool,
	saveCover bool,
) (needUpgrade bool, needGIFFlagTier0 bool) {
	return weiboInspectNeedsQualityUpgradeAt(meta, post, images, singleVideo, remoteSingleVid, saveCover, time.Now().UTC())
}

func weiboInspectNeedsQualityUpgradeAt(
	meta library.ItemMetadata,
	post weibo.Post,
	images []weibo.ImageAsset,
	singleVideo *weibo.VideoAsset,
	remoteSingleVid bool,
	saveCover bool,
	now time.Time,
) (needUpgrade bool, needGIFFlagTier0 bool) {
	// WB-2: Any Sina deleted-image placeholder GIF on disk MUST trigger repair/upgrade.
	if weiboHasPlaceholderGIFOnDisk(meta) {
		return true, false
	}
	if remoteSingleVid && singleVideo != nil {
		if singleVideo.Selected != nil && strings.TrimSpace(singleVideo.Selected.URL) != "" {
			if meta.DouyinVideo == nil {
				return true, false
			}
			if up, _ := compareWeiboVideoQualityInDirAt(meta.ItemDir, meta.DouyinVideo, singleVideo.Selected, now); up {
				return true, false
			}
		}
		// WB-3: Single-video cover upgrade when < v6 and local cover is low-res / thumbnail.
		if saveCover && strings.TrimSpace(singleVideo.CoverURL) != "" && meta.CacheStandardVersion < library.WeiboCacheStandardVersion &&
			!weiboSlotUnavailableInMissing(meta.Missing, "cover") {
			if covMF, hasCov := weiboFindMediaFileByRole(meta.Media, "cover"); hasCov {
				vidShort := 0
				if singleVideo.Selected != nil {
					vidShort = firstPositiveInt(singleVideo.Selected.ShortEdge, minPositiveIntService(singleVideo.Selected.Width, singleVideo.Selected.Height))
				}
				if vidShort == 0 && meta.DouyinVideo != nil {
					vidShort = minPositiveIntService(meta.DouyinVideo.Width, meta.DouyinVideo.Height)
				}
				if weiboCoverNeedsV6Upgrade(meta.ItemDir, covMF, singleVideo.CoverURL, vidShort) {
					return true, false
				}
			}
		}
	}
	localPages := len(meta.NotePages)
	for i := 0; i < localPages && i < len(images); i++ {
		pg := meta.NotePages[i]
		img := images[i]
		pageIdx := pg.Index
		if pageIdx <= 0 {
			pageIdx = i + 1
		}
		if img.Kind == weibo.MediaKindLivePhoto && strings.TrimSpace(pg.Motion) == "" {
			return true, false
		}
		if img.Kind == weibo.MediaKindVideo {
			if img.VideoStream != nil && pg.VideoInfo != nil {
				if up, _ := compareWeiboVideoQualityInDirAt(meta.ItemDir, pg.VideoInfo, img.VideoStream, now); up {
					return true, false
				}
			}
			if saveCover && strings.TrimSpace(img.URL) != "" && strings.TrimSpace(pg.Cover) != "" && meta.CacheStandardVersion < library.WeiboCacheStandardVersion &&
				!weiboSlotUnavailableInMissing(meta.Missing, fmt.Sprintf("page_%02d.cover", pageIdx)) {
				if covMF, hasCov := weiboFindMediaFileByPath(meta.Media, pg.Cover); hasCov {
					vidShort := 0
					if img.VideoStream != nil {
						vidShort = firstPositiveInt(img.VideoStream.ShortEdge, minPositiveIntService(img.VideoStream.Width, img.VideoStream.Height))
					}
					if vidShort == 0 && pg.VideoInfo != nil {
						vidShort = minPositiveIntService(pg.VideoInfo.Width, pg.VideoInfo.Height)
					}
					if weiboCoverNeedsV6Upgrade(meta.ItemDir, covMF, img.URL, vidShort) {
						return true, false
					}
				}
			}
		}
		if img.Kind == weibo.MediaKindGIF {
			isLocalGIFFile := strings.HasSuffix(strings.ToLower(strings.TrimSpace(pg.Image)), ".gif")
			hasLocalGIFVideo := strings.TrimSpace(pg.Video) != ""
			if !isLocalGIFFile && !hasLocalGIFVideo {
				remoteHasGIF := strings.HasSuffix(strings.ToLower(urlCleanPath(img.URL)), ".gif") || strings.TrimSpace(img.GIFVideoURL) != ""
				if remoteHasGIF {
					return true, false
				}
			}
			if isLocalGIFFile && !pg.GIF {
				needGIFFlagTier0 = true
			}
		}
		if (img.Kind == weibo.MediaKindImage || img.Kind == weibo.MediaKindLivePhoto) && img.Width > 0 && img.Height > 0 && strings.TrimSpace(pg.Image) != "" &&
			!weiboSlotUnavailableInMissing(meta.Missing, fmt.Sprintf("page_%02d", pageIdx)) {
			mw, mh := weiboLocalMediaDimsByPath(meta.Media, pg.Image)
			// WB-1: Compare against actual on-disk decoded pixels (falling back to manifest only if undecodable).
			lw, lh, _ := weiboEffectiveLocalImageDims(meta.ItemDir, pg.Image, firstPositiveInt(pg.Width, mw), firstPositiveInt(pg.Height, mh))
			effLocalPixels := int64(lw) * int64(lh)
			if pg.CheckedWidth > 0 && pg.CheckedHeight > 0 &&
				!library.WeiboCheckedShouldRetry(pg.CheckedReason, pg.CheckedAt, pg.CheckedRetryCount, now) {
				if cp := int64(pg.CheckedWidth) * int64(pg.CheckedHeight); cp > effLocalPixels {
					effLocalPixels = cp
				}
			}
			if effLocalPixels > 0 && int64(img.Width)*int64(img.Height) > effLocalPixels {
				return true, false
			}
			if (lw == 0 || lh == 0) && meta.CacheStandardVersion < library.WeiboCacheStandardVersion {
				return true, false
			}
		}
	}
	if len(images) == 0 && !remoteSingleVid && saveCover && meta.CacheStandardVersion < library.WeiboCacheStandardVersion &&
		!weiboSlotUnavailableInMissing(meta.Missing, "cover") {
		if weiboRemoteCardCoverURL(post) != "" && hasMediaRole(meta.Media, "cover") {
			return true, false
		}
	}
	return false, needGIFFlagTier0
}

func minPositiveIntService(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 || a < b {
		return a
	}
	return b
}

func repairWeiboGIFFlagsInMeta(meta *library.ItemMetadata) bool {
	if meta == nil {
		return false
	}
	mediaByPath := make(map[string]library.MediaFile, len(meta.Media))
	for _, mf := range meta.Media {
		if mf.Path != "" {
			mediaByPath[mf.Path] = mf
		}
	}
	changed := false
	for i := range meta.NotePages {
		rel := strings.TrimSpace(meta.NotePages[i].Image)
		if !meta.NotePages[i].GIF && strings.HasSuffix(strings.ToLower(rel), ".gif") {
			mf := mediaByPath[meta.NotePages[i].Image]
			if download.IsWeiboLocalPlaceholderImage(meta.ItemDir, meta.NotePages[i].Image, mf.Source, firstPositiveInt(mf.Width, meta.NotePages[i].Width), firstPositiveInt(mf.Height, meta.NotePages[i].Height), false) {
				continue
			}
			meta.NotePages[i].GIF = true
			changed = true
		}
	}
	for i := range meta.Media {
		rel := strings.TrimSpace(meta.Media[i].Path)
		if !meta.Media[i].GIF && strings.HasSuffix(strings.ToLower(rel), ".gif") {
			if download.IsWeiboLocalPlaceholderImage(meta.ItemDir, meta.Media[i].Path, meta.Media[i].Source, meta.Media[i].Width, meta.Media[i].Height, false) {
				continue
			}
			meta.Media[i].GIF = true
			changed = true
		}
	}
	return changed
}

// syncWeiboLocalMediaMetricsInMeta updates manifest image/cover dimensions and
// probed MP4 video metrics (width/height/FPS/bitrate/codec) from actual files on
// disk prior to stamping WeiboCacheStandardVersion (v6). Watermark-free
// companions (role "image_nowm") are untouched.
func syncWeiboLocalMediaMetricsInMeta(meta *library.ItemMetadata) bool {
	if meta == nil || strings.TrimSpace(meta.ItemDir) == "" {
		return false
	}
	changed := false
	dimsByPath := make(map[string][2]int, len(meta.Media))
	for i := range meta.Media {
		mf := &meta.Media[i]
		if (mf.Role != "image" && mf.Role != "cover") || strings.TrimSpace(mf.Path) == "" {
			continue
		}
		if full, err := library.ResolveItemPath(meta.ItemDir, mf.Path); err == nil {
			if dw, dh, ok := download.DecodeImageDimensions(full); ok {
				dimsByPath[mf.Path] = [2]int{dw, dh}
				if mf.Width != dw || mf.Height != dh {
					mf.Width = dw
					mf.Height = dh
					changed = true
				}
			}
		}
	}
	for i := range meta.NotePages {
		pg := &meta.NotePages[i]
		if pg.Image != "" {
			if d, ok := dimsByPath[pg.Image]; ok {
				if pg.Width != d[0] || pg.Height != d[1] {
					pg.Width = d[0]
					pg.Height = d[1]
					changed = true
				}
			}
		}
		if pg.VideoInfo != nil {
			eff, _, probed := download.ProbeWeiboLocalVideoInfo(meta.ItemDir, *pg.VideoInfo)
			if probed && weiboVideoMetricsDiffer(*pg.VideoInfo, eff) {
				*pg.VideoInfo = eff
				if eff.Width > 0 {
					pg.Width = eff.Width
				}
				if eff.Height > 0 {
					pg.Height = eff.Height
				}
				changed = true
			}
		}
	}
	if meta.DouyinVideo != nil {
		eff, _, probed := download.ProbeWeiboLocalVideoInfo(meta.ItemDir, *meta.DouyinVideo)
		if probed && weiboVideoMetricsDiffer(*meta.DouyinVideo, eff) {
			*meta.DouyinVideo = eff
			for i := range meta.Media {
				if meta.Media[i].Role == "video" && (meta.Media[i].Path == eff.File || eff.File == "") {
					if eff.Width > 0 && eff.Height > 0 {
						meta.Media[i].Width = eff.Width
						meta.Media[i].Height = eff.Height
					}
				}
			}
			changed = true
		}
	}
	return changed
}

func weiboVideoMetricsDiffer(a, b library.DouyinVideoInfo) bool {
	return a.Width != b.Width || a.Height != b.Height || a.FPS != b.FPS ||
		a.Bitrate != b.Bitrate || a.Codec != b.Codec || a.DynamicRange != b.DynamicRange
}

func weiboCanStampV4Tier0(meta library.ItemMetadata, removeWM bool, remoteEditCount int) bool {
	if library.IsAutoRecheckSkipped(meta) || meta.Status != "complete" || len(meta.Missing) > 0 || meta.CacheStandardVersion >= library.WeiboCacheStandardVersion {
		return false
	}
	if weiboHasPlaceholderGIFOnDisk(meta) {
		return false
	}
	if remoteEditCount > 0 && len(meta.EditHistory) == 0 {
		return false
	}
	if meta.EditCount > 0 && len(meta.EditHistory) == 0 {
		return false
	}
	if removeWM && library.WeiboNeedsNoWMBackfill(meta, true) {
		return false
	}
	return true
}

// stampWeiboStandardAndNoWMState records WeiboNoWMState based on the item's
// pre-stamp evaluation state and advances CacheStandardVersion to
// WeiboCacheStandardVersion (v6). Pure offline Tier 0 / Tier A paths never
// probe /oslarge/, so missing static slots are marked "checked" ONLY when
// WeiboNoWMAlreadyEvaluated was already true prior to stamping; otherwise they
// become "pending" so enabling WeiboRemoveWatermark later still backfills them.
func stampWeiboStandardAndNoWMState(meta *library.ItemMetadata) {
	if meta == nil {
		return
	}
	alreadyEval := library.WeiboNoWMAlreadyEvaluated(*meta)
	missingNoWM := len(library.WeiboStaticImageSlotsMissingNoWM(*meta)) > 0
	if missingNoWM {
		if alreadyEval {
			meta.WeiboNoWMState = library.WeiboNoWMStateChecked
		} else {
			meta.WeiboNoWMState = library.WeiboNoWMStatePending
		}
	} else if library.WeiboHasStaticImageSlots(*meta) {
		meta.WeiboNoWMState = library.WeiboNoWMStateChecked
	}
	meta.CacheStandardVersion = library.WeiboCacheStandardVersion
}

func weiboTextLooksTruncated(localBody, remoteText string, remoteLongFetched bool) bool {
	trimmed := strings.TrimSpace(localBody)
	if trimmed == "" {
		return false
	}
	for _, suf := range []string{
		"...展开", "…展开",
		"...全文", "…全文",
		"展开全文", "查看全文",
	} {
		if strings.HasSuffix(trimmed, suf) {
			return true
		}
	}
	if download.LooksLikeTruncatedTextPrefix(trimmed, remoteText) {
		return true
	}
	if remoteLongFetched && utf8.RuneCountInString(strings.TrimSpace(remoteText)) > utf8.RuneCountInString(trimmed)+10 {
		if strings.HasSuffix(trimmed, "...") || strings.HasSuffix(trimmed, "…") {
			return true
		}
		if download.LooksLikeTruncatedTextPrefix(trimmed, remoteText) {
			return true
		}
	}
	return false
}

func siteLinksToLibraryLinks(in []site.TextLink) []library.ItemLink {
	if len(in) == 0 {
		return nil
	}
	raw := make([]library.ItemLink, 0, len(in))
	for _, l := range in {
		raw = append(raw, library.ItemLink{Label: l.Label, URL: l.URL})
	}
	return library.SanitizeItemLinks(raw)
}

func weiboImagesHaveWatermarkFreeCandidate(images []weibo.ImageAsset, meta library.ItemMetadata) bool {
	if len(images) == 0 {
		return false
	}
	for i, img := range images {
		if img.Kind == weibo.MediaKindGIF || img.Kind == weibo.MediaKindVideo {
			continue
		}
		if strings.TrimSpace(img.WatermarkFreeURL) == "" {
			continue
		}
		if len(meta.NotePages) > 0 {
			if i >= len(meta.NotePages) {
				continue
			}
			pg := meta.NotePages[i]
			if strings.TrimSpace(pg.Image) == "" || pg.GIF || strings.EqualFold(pg.Kind, "video") || strings.EqualFold(pg.Kind, "gif") {
				continue
			}
			if strings.TrimSpace(pg.NoWatermark) == "" {
				return true
			}
		} else {
			return true
		}
	}
	return false
}

func allMissingAreWeiboUnavailable(missing []library.MissingRecord) bool {
	if len(missing) == 0 {
		return false
	}
	for _, m := range missing {
		if !strings.Contains(m.Reason, download.WeiboImageUnavailableReason) {
			return false
		}
	}
	return true
}

// 3. X posts 0-call list inspection.
func (b *Backend) inspectXCachedPost(post x.Post, meta library.ItemMetadata, queueOrigin string) cachedInspectDecision {
	dec := b.inspectXCachedPostDeferred(post, meta, queueOrigin)
	if dec.postInspect != nil {
		dec.postInspect()
		dec.postInspect = nil
	}
	return dec
}

func (b *Backend) inspectXCachedPostDeferred(post x.Post, meta library.ItemMetadata, queueOrigin string) (result cachedInspectDecision) {
	if meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked := false
	defer func() {
		result.qualityChecked = qualityChecked
		result = b.finalizeVersionReleasedInspectDecision(meta, result)
		result = b.finalizeDelayedQualityRecheckDecision(meta, queueOrigin, qualityChecked, result)
	}()
	if post.Unavailable || post.IsPreviewDisplay {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	if post.OriginUnavailable && meta.Origin != nil && !meta.Origin.Unavailable {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	if post.IsQuote && post.Quoted == nil && !post.OriginUnavailable && meta.Origin != nil {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked = true
	origMissingMediaIDs := library.ItemHasMissingMediaIDs(meta)
	var derivedChanged bool
	meta, derivedChanged = prepareMetaWithDerivedMediaIDs(meta)

	focalMediaItems, focalSingleVideo, _ := post.EffectiveMediaWithOrigin()
	hasRemoteThreadParts := len(post.ThreadAncestors) > 0 || len(post.Thread) > 0
	hasThreadExtraMedia := false
	mediaItems := focalMediaItems
	singleVideo := focalSingleVideo
	if hasRemoteThreadParts {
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
		if hasThreadExtraMedia {
			var combined []x.MediaItem
			for i := range post.ThreadAncestors {
				combined = append(combined, collectXThreadPartMedia(&post.ThreadAncestors[i])...)
			}
			if focalSingleVideo != nil {
				combined = append(combined, *focalSingleVideo)
			} else {
				combined = append(combined, focalMediaItems...)
			}
			for i := range post.Thread {
				combined = append(combined, collectXThreadPartMedia(&post.Thread[i])...)
			}
			for i := range combined {
				combined[i].Index = i + 1
			}
			mediaItems = combined
			singleVideo = nil
		}
	}
	var remoteMediaKeys []string
	fpKind := "dynamic"
	fpPages := len(mediaItems)
	fpVidDur := 0
	if singleVideo != nil {
		fpKind = "video"
		fpPages = 0
		fpVidDur = singleVideo.DurationSec
		if mk := library.SanitizeMediaToken(singleVideo.MediaKey); mk != "" {
			remoteMediaKeys = []string{mk}
		}
	} else if len(mediaItems) == 1 && mediaItems[0].Kind == x.MediaKindVideo && !mediaItems[0].GIF {
		fpKind = "video"
		fpPages = 0
		fpVidDur = mediaItems[0].DurationSec
		if mk := library.SanitizeMediaToken(mediaItems[0].MediaKey); mk != "" {
			remoteMediaKeys = []string{mk}
		}
	} else {
		for _, m := range mediaItems {
			if mk := library.SanitizeMediaToken(m.MediaKey); mk != "" {
				remoteMediaKeys = append(remoteMediaKeys, mk)
			}
		}
	}
	xEdits, _ := xEditMetadata(&post)
	fp := download.WorkConflictFingerprint(
		"x",
		fpKind,
		post.ID,
		remoteMediaKeys,
		xEdits,
		fpPages,
		fpVidDur,
		post.Text,
	)
	originTag := firstNonEmpty(queueOrigin, "cache_queue")

	makeConflict := func(reasonKind, remoteSummary string) cachedInspectDecision {
		var via *library.ItemVia
		if meta.Via != nil {
			cp := *meta.Via
			via = &cp
		}
		authorName := firstNonEmpty(formatXDisplayName(post.Author.Name, post.Author.ScreenName), meta.Author.Name)
		dec := cachedInspectDecision{
			action: inspectConflict,
			conflict: cacheConflictRecord{
				ItemKey:           meta.ItemKey,
				Site:              "x",
				Kind:              meta.Kind,
				TargetID:          post.ID,
				AuthorUID:         firstNonEmpty(post.Author.RestID, itemAuthorUIDString(meta)),
				AuthorName:        authorName,
				Title:             firstNonEmpty(trimQueueSummaryTitle(post.Text), meta.Title, post.ID),
				Origin:            originTag,
				ReasonKind:        reasonKind,
				LocalSummary:      summarizeLocalItem(meta),
				RemoteSummary:     remoteSummary,
				RemoteFingerprint: fp,
				Via:               via,
			},
		}
		if derivedChanged && b != nil && b.lib != nil && strings.TrimSpace(meta.ItemKey) != "" {
			itemKeyCopy := meta.ItemKey
			dec.postInspect = func() {
				b.persistOfflineDerivedMediaIDs(site.X, itemKeyCopy)
			}
		}
		return dec
	}

	var postInspectActions []func()
	appendPostInspect := func(fn func()) {
		if fn != nil {
			postInspectActions = append(postInspectActions, fn)
		}
	}
	withPostInspect := func(dec cachedInspectDecision) cachedInspectDecision {
		if len(postInspectActions) == 1 {
			dec.postInspect = postInspectActions[0]
		} else if len(postInspectActions) > 1 {
			fns := postInspectActions
			dec.postInspect = func() {
				for _, fn := range fns {
					fn()
				}
			}
		}
		return dec
	}

	// DEC-093 / DEC-096: Detect older X article posts (direct, retweeted, or
	// quoted) stored only as a degraded CardKindArticle stub (no ItemArticle)
	// so they upgrade via TweetDetail without tripping false text/media conflicts.
	effArt, _ := post.EffectiveArticle()
	localDegradedArticle := meta.Article == nil &&
		(xPostHasArticleSignal(&post, 0) ||
			(meta.Card != nil && strings.EqualFold(strings.TrimSpace(meta.Card.Kind), "article")) ||
			metaOriginHasArticleCard(meta.Origin, 0))
	if localDegradedArticle && meta.CacheStandardVersion < library.XCacheStandardVersion {
		return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
	}
	// Issue #215: Detect existing < v4 X Article items that now expose additional
	// unreferenced media_entities images (or missing cover).
	needArticleMediaUpgrade := meta.Article != nil && effArt != nil &&
		meta.CacheStandardVersion < library.XCacheStandardVersion &&
		xArticleHasAdditionalMedia(meta.Article, effArt)

	// Handle multi-tweet threads on UserTweets list where only the focal tweet is present in post,
	// and align localFocalText whenever meta.Thread holds multi-part concatenated text.
	// Note: X UserTweets frequently omits self_thread.id_str even for self-reply threads,
	// so treat any unstitched list item matching a focal segment of meta.Thread (len > 1)
	// as an unstitched thread list item.
	hasFocalThreadPart := false
	if len(meta.Thread) > 1 && len(post.Thread) == 0 && len(post.ThreadAncestors) == 0 {
		for _, tp := range meta.Thread {
			if strings.TrimSpace(tp.ID) == strings.TrimSpace(post.ID) {
				hasFocalThreadPart = true
				break
			}
		}
	}
	unstitchedThreadOnList := hasFocalThreadPart ||
		(strings.TrimSpace(post.SelfThreadID) != "" && len(post.Thread) == 0 && len(post.ThreadAncestors) == 0 && len(meta.Thread) > 1)
	if unstitchedThreadOnList && singleVideo != nil && len(mediaItems) == 0 {
		mediaItems = []x.MediaItem{*singleVideo}
	}
	localFocalText := library.EffectiveBodyText(meta)
	localComparePages := meta.NotePages
	if len(meta.Thread) > 1 {
		for _, tp := range meta.Thread {
			if strings.TrimSpace(tp.ID) == strings.TrimSpace(post.ID) {
				if strings.TrimSpace(tp.Text) != "" {
					localFocalText = tp.Text
				}
				if unstitchedThreadOnList {
					var sub []library.NotePageRecord
					for _, idx := range tp.MediaIndexes {
						if idx >= 1 && idx <= len(meta.NotePages) {
							sub = append(sub, meta.NotePages[idx-1])
						}
					}
					localComparePages = sub
				}
				break
			}
		}
	}

	localSingleVid := (meta.DouyinVideo != nil || hasMissingItem(meta.Missing, "video.mp4")) && len(meta.NotePages) == 0
	var remoteSingleVidItem *x.MediaItem
	if !unstitchedThreadOnList && effArt == nil && !hasThreadExtraMedia {
		if singleVideo != nil {
			remoteSingleVidItem = singleVideo
		} else if len(mediaItems) == 1 && mediaItems[0].Kind == x.MediaKindVideo && !mediaItems[0].GIF &&
			(mediaItems[0].HLSOnly || strings.TrimSpace(mediaItems[0].VideoURL) != "" || localSingleVid) {
			remoteSingleVidItem = &mediaItems[0]
		}
	}
	remoteSingleVid := remoteSingleVidItem != nil
	needNoteTweetUpgrade := false
	needSupersetEnrichment := false
	isPureDeletion := false
	compareSingleVidInfo := meta.DouyinVideo

	if hasValidLocalCache(meta) {
		// Check X edit revision history (edit_tweet_ids).
		if len(post.EditTweetIDs) > 1 {
			remoteEdits := len(post.EditTweetIDs) - 1
			latestID := strings.TrimSpace(post.EditTweetIDs[len(post.EditTweetIDs)-1])
			if (meta.EditCount == 0 && latestID != "" && latestID != strings.TrimSpace(post.ID) && latestID != strings.TrimSpace(meta.RawID)) ||
				(meta.EditCount > 0 && remoteEdits > meta.EditCount) {
				if substantiveTextChanged(localFocalText, post.Text) {
					return makeConflict(ConflictReasonText, fmt.Sprintf("源站帖子已产生新编辑版本（共 %d 次编辑）", remoteEdits))
				}
				return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站帖子已产生新编辑版本（共 %d 次编辑）", remoteEdits))
			}
		}

		if !unstitchedThreadOnList && isSafeXSupersetEnrichment(meta, localComparePages, localSingleVid, mediaItems, remoteSingleVidItem, remoteSingleVid, effArt != nil) {
			needSupersetEnrichment = true
		} else if matchedIdxs, ok := matchXPureDeletionService(meta, localComparePages, localSingleVid, mediaItems, remoteSingleVidItem, remoteSingleVid); ok {
			isPureDeletion = true
			if !remoteSingleVid {
				aligned := make([]library.NotePageRecord, len(matchedIdxs))
				for i, li := range matchedIdxs {
					aligned[i] = localComparePages[li]
				}
				localComparePages = aligned
			} else if len(matchedIdxs) == 1 && localComparePages[matchedIdxs[0]].VideoInfo != nil {
				cp := *localComparePages[matchedIdxs[0]].VideoInfo
				compareSingleVidInfo = &cp
			}
		} else {
			if !unstitchedThreadOnList && remoteSingleVid != localSingleVid {
				return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站帖子媒体结构已变更（当前 %d 项媒体）", len(mediaItems)))
			}
			if remoteSingleVid && remoteSingleVidItem != nil {
				remoteKey := library.SanitizeMediaToken(remoteSingleVidItem.MediaKey)
				localKey := metaVideoMediaID(meta)
				if localKey != "" && library.MediaIDsConflict("x", localKey, remoteKey, xMediaItemRemoteURLs(*remoteSingleVidItem)...) {
					return makeConflict(ConflictReasonMedia, "源站帖子视频已替换")
				}
				if meta.Duration > 0 && remoteSingleVidItem.DurationSec > 0 && durationDiffExceeds(meta.Duration, remoteSingleVidItem.DurationSec) {
					return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站帖子视频时长变更为 %d 秒", remoteSingleVidItem.DurationSec))
				}
			} else if !remoteSingleVid {
				if len(mediaItems) != len(localComparePages) {
					return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站帖子媒体数量变更为 %d 项", len(mediaItems)))
				}
				for i := 0; i < len(localComparePages) && i < len(mediaItems); i++ {
					remoteKey := library.SanitizeMediaToken(mediaItems[i].MediaKey)
					localKey := library.SanitizeMediaToken(localComparePages[i].MediaID)
					if localKey == "" && !unstitchedThreadOnList {
						localKey = library.NotePageMediaID(meta, i)
					}
					if localKey != "" && library.MediaIDsConflict("x", localKey, remoteKey, xMediaItemRemoteURLs(mediaItems[i])...) {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 项帖子媒体已替换", i+1))
					}
					localKind := normalizeStoredNotePageKind(localComparePages[i].Kind, localComparePages[i].GIF)
					remoteKind := "image"
					if mediaItems[i].GIF || mediaItems[i].Kind == x.MediaKindGIF {
						remoteKind = "gif"
					} else if mediaItems[i].Kind == x.MediaKindVideo {
						remoteKind = "video"
					}
					if localKind != remoteKind {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 项帖子媒体类型变更为 %s", i+1, remoteKind))
					}
				}
			}
		}

		if substantiveTextChanged(localFocalText, post.Text) {
			// DEC-096: Exempt note_tweet truncated prefix expansion (and truncated
			// timeline previews when local already has full note_tweet text).
			if download.LooksLikeTruncatedTextPrefix(localFocalText, post.Text) {
				needNoteTweetUpgrade = true
			} else if !download.LooksLikeTruncatedTextPrefix(post.Text, localFocalText) {
				return makeConflict(ConflictReasonText, "源站帖子正文已编辑")
			}
		}
		if !unstitchedThreadOnList && !substantiveTextChanged(localFocalText, post.Text) {
			remoteLinks := MapSiteTextLinks(x.BuildPostLinks(&post))
			hasPendingTextConflict := b.conflicts != nil && b.conflicts.hasPendingTextConflictForItem(meta.ItemKey)
			if cleanedMeta, hadLegacy := cleanLegacyTextInItem(meta, remoteLinks); hadLegacy {
				itemKeyCopy := meta.ItemKey
				linksCopy := append([]TextLinkDTO(nil), remoteLinks...)
				meta = cleanedMeta
				appendPostInspect(func() {
					if hasPendingTextConflict {
						_, _ = b.reconcileLiveLegacyTextConflict(itemKeyCopy, linksCopy)
						return
					}
					b.cleanLocalLegacyTextMetadata(string(site.X), itemKeyCopy, linksCopy)
				})
			} else if hasPendingTextConflict {
				itemKeyCopy := meta.ItemKey
				linksCopy := append([]TextLinkDTO(nil), remoteLinks...)
				appendPostInspect(func() {
					b.reconcileLiveLegacyTextConflict(itemKeyCopy, linksCopy)
				})
			}
		}
	}

	// (c) Degraded / HLS-only / quality downgrade -> keep V1 untouched.
	if remoteSingleVid && remoteSingleVidItem != nil {
		vidItem := *remoteSingleVidItem
		if (vidItem.HLSOnly || strings.TrimSpace(vidItem.VideoURL) == "") && compareSingleVidInfo != nil && compareSingleVidInfo.File != "" {
			return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
		}
		if compareSingleVidInfo != nil && compareSingleVidInfo.File != "" {
			localShort := shortEdgePixels(compareSingleVidInfo.Width, compareSingleVidInfo.Height)
			remoteShort := shortEdgePixels(vidItem.Width, vidItem.Height)
			if localShort > 0 && remoteShort > 0 && remoteShort < localShort {
				return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
			}
			if localShort == remoteShort && compareSingleVidInfo.Bitrate > 0 && vidItem.VideoBitrate > 0 && vidItem.VideoBitrate < compareSingleVidInfo.Bitrate {
				return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
			}
		}
	} else if !remoteSingleVid && !needSupersetEnrichment {
		for i := 0; i < len(localComparePages) && i < len(mediaItems); i++ {
			rm := mediaItems[i]
			lp := localComparePages[i]
			if rm.Kind != x.MediaKindVideo || rm.GIF || lp.Video == "" {
				continue
			}
			if rm.HLSOnly || strings.TrimSpace(rm.VideoURL) == "" {
				return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
			}
			if lp.VideoInfo != nil {
				localShort := shortEdgePixels(lp.VideoInfo.Width, lp.VideoInfo.Height)
				remoteShort := shortEdgePixels(rm.Width, rm.Height)
				if localShort > 0 && remoteShort > 0 && remoteShort < localShort {
					return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
				}
				if localShort == remoteShort && lp.VideoInfo.Bitrate > 0 && rm.VideoBitrate > 0 && rm.VideoBitrate < lp.VideoInfo.Bitrate {
					return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
				}
			}
		}
	}

	// Missing local media ID guard (#295): when existing valid local media lacks a
	// verified media ID even after offline derivation, never silently replace it via
	// automatic quality upgrade; raise ConflictReasonMedia when dims differ or an
	// upgrade would overwrite an existing local file.
	if hasValidLocalCache(meta) && !unstitchedThreadOnList && !needSupersetEnrichment && !isPureDeletion {
		if remoteSingleVid && remoteSingleVidItem != nil && compareSingleVidInfo != nil &&
			strings.TrimSpace(compareSingleVidInfo.File) != "" && metaVideoMediaID(meta) == "" {
			if serviceLocalVideoDimsDiffer(meta, compareSingleVidInfo, 0, 0, remoteSingleVidItem.Width, remoteSingleVidItem.Height) {
				return makeConflict(ConflictReasonMedia, "旧清单缺少媒体标识，无法确认帖子视频是否同源，已保护本地原文件")
			}
		} else if !remoteSingleVid {
			for i := 0; i < len(localComparePages) && i < len(mediaItems); i++ {
				lp := localComparePages[i]
				rm := mediaItems[i]
				if library.NotePageMediaID(meta, i) != "" {
					continue
				}
				if rm.Kind == x.MediaKindPhoto && strings.TrimSpace(lp.Image) != "" {
					if serviceLocalImageDimsDiffer(meta, lp.Image, lp.Width, lp.Height, rm.Width, rm.Height) {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 项旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
					}
				} else if rm.Kind == x.MediaKindVideo && !rm.GIF && strings.TrimSpace(lp.Video) != "" {
					if serviceLocalVideoDimsDiffer(meta, lp.VideoInfo, lp.Width, lp.Height, rm.Width, rm.Height) {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 项旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
					}
				}
			}
		}
	}

	// (b) Safe upgrade / completion.
	if needSupersetEnrichment || needNoteTweetUpgrade || needArticleMediaUpgrade {
		return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
	}
	if library.NeedsCompletion(meta) {
		if !allMissingAreXUnrecoverable(meta.Missing, mediaItems) {
			return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
		}
	}
	saveCover := b == nil || b.GetSettings().Download.SaveCover
	if remoteSingleVid && remoteSingleVidItem != nil {
		singleVidUnverified := !isPureDeletion && compareSingleVidInfo != nil &&
			strings.TrimSpace(compareSingleVidInfo.File) != "" && metaVideoMediaID(meta) == ""
		if !remoteSingleVidItem.HLSOnly && strings.TrimSpace(remoteSingleVidItem.VideoURL) != "" {
			if compareSingleVidInfo == nil || compareSingleVidInfo.File == "" {
				return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
			}
			localShort := shortEdgePixels(compareSingleVidInfo.Width, compareSingleVidInfo.Height)
			remoteShort := shortEdgePixels(remoteSingleVidItem.Width, remoteSingleVidItem.Height)
			vidUpgrade := (localShort > 0 && remoteShort > localShort) ||
				(localShort == remoteShort && remoteSingleVidItem.VideoBitrate > 0 &&
					(compareSingleVidInfo.Bitrate == 0 || remoteSingleVidItem.VideoBitrate > compareSingleVidInfo.Bitrate))
			if vidUpgrade {
				if singleVidUnverified {
					return makeConflict(ConflictReasonMedia, "旧清单缺少媒体标识，无法确认帖子视频是否同源，已保护本地原文件")
				}
				return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
			}
		}
		if saveCover {
			if coverURLs := xMediaImageURLs(*remoteSingleVidItem); len(coverURLs) > 0 {
				if !hasMediaRole(meta.Media, "cover") {
					return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
				}
				if coverMF, ok := findMediaRoleFile(meta.Media, "cover"); ok {
					if xLocalImageNeedsUpgrade(meta, coverMF, 0, 0, coverURLs, 0, 0, true) {
						if singleVidUnverified {
							return makeConflict(ConflictReasonMedia, "旧清单缺少媒体标识，无法确认帖子视频是否同源，已保护本地原文件")
						}
						return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
					}
				}
			}
		}
	} else if !remoteSingleVid {
		belowStd := meta.CacheStandardVersion < library.XCacheStandardVersion
		for i := 0; i < len(localComparePages) && i < len(mediaItems); i++ {
			lp := localComparePages[i]
			rm := mediaItems[i]
			if rm.Unavailable {
				continue
			}
			slotID := library.SanitizeMediaToken(lp.MediaID)
			if slotID == "" && !unstitchedThreadOnList && !isPureDeletion {
				slotID = library.NotePageMediaID(meta, i)
			}
			slotUnverified := !unstitchedThreadOnList && !isPureDeletion && slotID == "" &&
				(strings.TrimSpace(lp.Image) != "" || strings.TrimSpace(lp.Video) != "" || strings.TrimSpace(lp.Motion) != "")
			switch {
			case rm.Kind == x.MediaKindPhoto:
				if lp.Image != "" {
					if imgURLs := xMediaImageURLs(rm); len(imgURLs) > 0 {
						localMF, _ := findMediaPathFile(meta.Media, lp.Image)
						if localMF.Path == "" {
							localMF.Path = lp.Image
						}
						if xLocalImageNeedsUpgrade(meta, localMF, lp.Width, lp.Height, imgURLs, rm.Width, rm.Height, false) {
							if slotUnverified {
								return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 项旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
							}
							return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
						}
					}
				}
			case rm.Kind == x.MediaKindVideo || rm.Kind == x.MediaKindGIF || rm.GIF:
				if coverURLs := xMediaImageURLs(rm); len(coverURLs) > 0 {
					if lp.Cover == "" {
						if belowStd {
							return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
						}
					} else {
						localMF, _ := findMediaPathFile(meta.Media, lp.Cover)
						if localMF.Path == "" {
							localMF.Path = lp.Cover
						}
						// Video/GIF covers use 0,0 fallback & remote dims (never video dims).
						if xLocalImageNeedsUpgrade(meta, localMF, 0, 0, coverURLs, 0, 0, true) {
							if slotUnverified {
								return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 项旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
							}
							return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
						}
					}
				}
			}
			if rm.Kind != x.MediaKindVideo || rm.GIF || rm.HLSOnly || strings.TrimSpace(rm.VideoURL) == "" {
				continue
			}
			if lp.Video == "" {
				return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
			}
			vi := lp.VideoInfo
			vidPageUpgrade := false
			if vi == nil {
				if belowStd {
					vidPageUpgrade = true
				} else {
					localW, localH := lp.Width, lp.Height
					if localW <= 0 || localH <= 0 {
						if mf, ok := findMediaPathFile(meta.Media, lp.Video); ok {
							localW, localH = mf.Width, mf.Height
						}
					}
					localShort := shortEdgePixels(localW, localH)
					remoteShort := shortEdgePixels(rm.Width, rm.Height)
					if localShort > 0 && remoteShort > localShort {
						vidPageUpgrade = true
					}
				}
			} else {
				localShort := shortEdgePixels(vi.Width, vi.Height)
				remoteShort := shortEdgePixels(rm.Width, rm.Height)
				if localShort > 0 && remoteShort > localShort {
					vidPageUpgrade = true
				} else if localShort == remoteShort && rm.VideoBitrate > 0 &&
					(vi.Bitrate == 0 || rm.VideoBitrate > vi.Bitrate) {
					vidPageUpgrade = true
				}
			}
			if vidPageUpgrade {
				if slotUnverified {
					return makeConflict(ConflictReasonMedia, fmt.Sprintf("第 %02d 项旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1))
				}
				return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
			}
		}
	}
	// Check X Article cover and inline block image upgrades against real on-disk dimensions.
	if meta.Article != nil && effArt != nil {
		if effArt.Cover != nil {
			if covURLs := collectXArticleImageURLs(effArt.Cover); len(covURLs) > 0 {
				if strings.TrimSpace(meta.Article.CoverRel) == "" {
					if meta.CacheStandardVersion < library.XCacheStandardVersion {
						return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
					}
				} else {
					localMF, _ := findMediaPathFile(meta.Media, meta.Article.CoverRel)
					if localMF.Path == "" {
						localMF.Path = meta.Article.CoverRel
					}
					covDimensionless := effArt.Cover.Width <= 0 || effArt.Cover.Height <= 0
					if xLocalImageNeedsUpgrade(meta, localMF, 0, 0, covURLs, effArt.Cover.Width, effArt.Cover.Height, covDimensionless) {
						return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
					}
				}
			}
		}
		var localImgRels []string
		for _, blk := range meta.Article.Blocks {
			if rel := strings.TrimSpace(blk.MediaRel); rel != "" {
				localImgRels = append(localImgRels, rel)
			}
		}
		var remoteImgs []*x.ArticleImage
		for _, blk := range effArt.Blocks {
			if blk.Image != nil {
				remoteImgs = append(remoteImgs, blk.Image)
			}
		}
		for i := 0; i < len(localImgRels) && i < len(remoteImgs); i++ {
			imgURLs := collectXArticleImageURLs(remoteImgs[i])
			if len(imgURLs) == 0 {
				continue
			}
			localMF, _ := findMediaPathFile(meta.Media, localImgRels[i])
			if localMF.Path == "" {
				localMF.Path = localImgRels[i]
			}
			if xLocalImageNeedsUpgrade(meta, localMF, 0, 0, imgURLs, remoteImgs[i].Width, remoteImgs[i].Height, false) {
				return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
			}
		}
	}
	// Card-only posts: check card cover upgrades via ShouldUpgradeLocalImageSlot (including < v5 _large -> _original).
	if meta.Article == nil && !remoteSingleVid && len(mediaItems) == 0 &&
		len(meta.NotePages) == 0 && meta.DouyinVideo == nil && saveCover {
		if cardCover := xPostCardCoverURL(&post); cardCover != "" {
			cardCoverURLs := []string{cardCover}
			if !hasMediaRole(meta.Media, "cover") {
				if meta.CacheStandardVersion < library.XCacheStandardVersion {
					return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
				}
			} else if coverMF, ok := findMediaRoleFile(meta.Media, "cover"); ok {
				if xLocalImageNeedsUpgrade(meta, coverMF, 0, 0, cardCoverURLs, 0, 0, true) {
					return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
				}
			}
		}
	}
	if hasRemoteThreadParts && len(post.ThreadAncestors)+1+len(post.Thread) > len(meta.Thread) {
		return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
	}
	// DEC-096: UserTweets only carries SelfThreadID (without stitched Thread);
	// trigger one TweetDetail lookup when below XCacheStandardVersion so new
	// self-reply segments & ThreadAncestors are backfilled and stamped current std.
	if strings.TrimSpace(post.SelfThreadID) != "" && meta.CacheStandardVersion < library.XCacheStandardVersion {
		return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
	}

	// DEC-091 / DEC-096 Tier 0 lock-free metadata backfill via postInspect.
	postCopy := post
	needXMediaIDTier0 := origMissingMediaIDs || meta.NeedsMediaIDBackfill
	if !unstitchedThreadOnList && !isPureDeletion {
		if remoteSingleVid && remoteSingleVidItem != nil && meta.DouyinVideo != nil {
			remKey := library.SanitizeMediaToken(remoteSingleVidItem.MediaKey)
			curID := library.SanitizeMediaToken(meta.DouyinVideo.MediaID)
			if remKey != "" && (curID == "" || library.IsDerivedXURLMediaID(curID)) {
				needXMediaIDTier0 = true
			}
		} else if !remoteSingleVid {
			for i := 0; i < len(meta.NotePages) && i < len(mediaItems); i++ {
				remKey := library.SanitizeMediaToken(mediaItems[i].MediaKey)
				curID := library.SanitizeMediaToken(meta.NotePages[i].MediaID)
				if remKey != "" && (curID == "" || library.IsDerivedXURLMediaID(curID)) {
					needXMediaIDTier0 = true
					break
				}
			}
		}
	}
	if b != nil && b.lib != nil && strings.TrimSpace(meta.ItemKey) != "" && (needXMediaIDTier0 || xNeedsTier0MetadataBackfill(meta, &postCopy)) {
		itemKeyCopy := meta.ItemKey
		keysCopy := append([]string(nil), remoteMediaKeys...)
		pageMediaKeys := make([]string, len(mediaItems))
		for i, rm := range mediaItems {
			pageMediaKeys[i] = library.SanitizeMediaToken(rm.MediaKey)
		}
		canBackfillIDs := !unstitchedThreadOnList && !isPureDeletion
		appendPostInspect(func() {
			fresh, ok, gErr := b.lib.GetItem(itemKeyCopy)
			if gErr != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
				return
			}
			changed := false
			if canBackfillIDs {
				if dChanged, _ := library.DeriveMissingMediaIDsFromDiskIfMissing(&fresh); dChanged {
					changed = true
				}
				if remoteSingleVid && fresh.DouyinVideo != nil && len(keysCopy) > 0 && keysCopy[0] != "" {
					if fresh.DouyinVideo.MediaID == "" || library.IsDerivedXURLMediaID(fresh.DouyinVideo.MediaID) {
						fresh.DouyinVideo.MediaID = keysCopy[0]
						changed = true
					}
					if len(fresh.AssetIDs) == 0 || (len(fresh.AssetIDs) == 1 && library.IsDerivedXURLMediaID(fresh.AssetIDs[0])) {
						fresh.AssetIDs = []string{keysCopy[0]}
						changed = true
					}
				} else if !remoteSingleVid && len(fresh.NotePages) == len(pageMediaKeys) && len(pageMediaKeys) > 0 {
					anyPageUpdated := false
					for i := range fresh.NotePages {
						if pageMediaKeys[i] == "" {
							continue
						}
						if fresh.NotePages[i].MediaID == "" || library.IsDerivedXURLMediaID(fresh.NotePages[i].MediaID) {
							fresh.NotePages[i].MediaID = pageMediaKeys[i]
							if fresh.NotePages[i].VideoInfo != nil && (fresh.NotePages[i].VideoInfo.MediaID == "" || library.IsDerivedXURLMediaID(fresh.NotePages[i].VideoInfo.MediaID)) {
								fresh.NotePages[i].VideoInfo.MediaID = pageMediaKeys[i]
							}
							anyPageUpdated = true
							changed = true
						}
					}
					if fresh.Article == nil && anyPageUpdated && len(keysCopy) == len(fresh.NotePages) {
						fresh.AssetIDs = keysCopy
						changed = true
					}
				}
				if fresh.NeedsMediaIDBackfill && !library.ItemHasMissingMediaIDs(fresh) {
					fresh.NeedsMediaIDBackfill = false
					changed = true
				}
			}
			if fresh.CacheStandardVersion < library.XCacheStandardVersion {
				if syncXDiskImageDimensions(&fresh) {
					changed = true
				}
			}
			if applyXTier0MetadataBackfill(&fresh, &postCopy) {
				changed = true
			}
			if !changed {
				return
			}
			if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr == nil && b.events != nil {
				b.events.PublishSite(EventLibraryChanged, string(site.X), itemKeyCopy)
			}
		})
	}

	return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
}

func xMediaImageURLs(m x.MediaItem) []string {
	var out []string
	seen := make(map[string]bool, 2)
	for _, raw := range []string{m.ImageURL, m.PublicPreviewURL} {
		if u := strings.TrimSpace(raw); u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

func xLocalImageNeedsUpgrade(meta library.ItemMetadata, mf library.MediaFile, fallbackW, fallbackH int, remoteURLs []string, remoteW, remoteH int, isCover bool) bool {
	if len(remoteURLs) == 0 {
		return false
	}
	localFull := ""
	if strings.TrimSpace(meta.ItemDir) != "" && strings.TrimSpace(mf.Path) != "" {
		if full, err := library.ResolveItemPath(meta.ItemDir, mf.Path); err == nil {
			localFull = full
		}
	}
	lw, lh := mf.Width, mf.Height
	if lw <= 0 {
		lw = fallbackW
	}
	if lh <= 0 {
		lh = fallbackH
	}
	return download.ShouldUpgradeLocalImageSlot(
		localFull,
		mf.Path,
		mf.Source,
		lw,
		lh,
		remoteURLs,
		remoteW,
		remoteH,
		download.XImageSlotUpgradeOptions(meta.CacheStandardVersion, remoteURLs, isCover),
	)
}

func syncXDiskImageDimensions(meta *library.ItemMetadata) bool {
	if meta == nil || strings.TrimSpace(meta.ItemDir) == "" {
		return false
	}
	changed := false
	decodedByPath := make(map[string][2]int)
	for i := range meta.Media {
		mf := &meta.Media[i]
		if mf.Role != "image" && mf.Role != "cover" {
			continue
		}
		if full, rErr := library.ResolveItemPath(meta.ItemDir, mf.Path); rErr == nil {
			if dw, dh, dOK := download.DecodeImageDimensions(full); dOK {
				decodedByPath[mf.Path] = [2]int{dw, dh}
				if mf.Width != dw || mf.Height != dh {
					mf.Width = dw
					mf.Height = dh
					changed = true
				}
			}
		}
	}
	for i := range meta.NotePages {
		pg := &meta.NotePages[i]
		if pg.Kind == "video" || pg.GIF || pg.Image == "" {
			continue
		}
		if dims, ok := decodedByPath[pg.Image]; ok {
			if pg.Width != dims[0] || pg.Height != dims[1] {
				pg.Width = dims[0]
				pg.Height = dims[1]
				changed = true
			}
		}
	}
	return changed
}

func buildLibraryReplyTarget(rt *site.ReplyTarget, siteID string) *library.ItemReplyTarget {
	if rt == nil {
		return nil
	}
	return library.SanitizeItemReplyTarget(&library.ItemReplyTarget{
		StatusID:   rt.StatusID,
		UserID:     rt.UserID,
		ScreenName: rt.ScreenName,
	}, siteID)
}

func buildLibraryOriginFromNested(n *site.NestedOriginSummary) *library.ItemOrigin {
	if n == nil {
		return nil
	}
	var card *library.ItemRichCard
	if n.Card != nil {
		card = &library.ItemRichCard{
			Kind:  n.Card.Kind,
			Label: n.Card.Label,
			Title: n.Card.Title,
			Desc:  n.Card.Desc,
			URL:   n.Card.URL,
		}
	}
	return &library.ItemOrigin{
		Site:         string(n.Site),
		ID:           n.ID,
		CanonicalURL: n.CanonicalURL,
		Author: library.ItemAuthor{
			Site:     string(n.Site),
			UID:      n.AuthorUID,
			UniqueID: n.AuthorUniqueID,
			Name:     n.AuthorName,
			Face:     n.AuthorFace,
		},
		PubTs:             n.PubTs,
		Text:              n.Text,
		Links:             siteLinksToLibraryLinks(n.Links),
		Card:              card,
		InReplyTo:         buildLibraryReplyTarget(n.InReplyTo, string(n.Site)),
		Unavailable:       n.Unavailable,
		UnavailableReason: n.UnavailableReason,
	}
}

func buildLibraryOriginFromXPost(post *x.Post) *library.ItemOrigin {
	if post == nil {
		return nil
	}
	var orig *x.Post
	if post.IsRetweet && post.Retweeted != nil {
		orig = post.Retweeted
	} else if post.IsQuote && post.Quoted != nil {
		orig = post.Quoted
	}
	if orig == nil {
		return nil
	}
	var card *library.ItemRichCard
	if orig.Card != nil {
		card = &library.ItemRichCard{
			Kind:  orig.Card.Kind,
			Label: orig.Card.Label,
			Title: orig.Card.Title,
			Desc:  orig.Card.Desc,
			URL:   x.SafePublicWebURL(orig.Card.URL),
		}
	}
	return &library.ItemOrigin{
		Site:         string(site.X),
		ID:           strings.TrimSpace(orig.ID),
		CanonicalURL: x.SafePublicWebURL(orig.CanonicalURL),
		Author: library.ItemAuthor{
			Site:     string(site.X),
			UID:      strings.TrimSpace(orig.Author.RestID),
			UniqueID: strings.TrimSpace(orig.Author.ScreenName),
			Name:     firstNonEmpty(strings.TrimSpace(orig.Author.Name), strings.TrimSpace(orig.Author.ScreenName), strings.TrimSpace(orig.Author.RestID)),
			Face:     x.SafePublicImageURL(orig.Author.AvatarURL),
		},
		PubTs:             orig.CreatedAt,
		Text:              strings.TrimSpace(orig.FullThreadText()),
		Links:             siteLinksToLibraryLinks(x.BuildPostLinks(orig)),
		Card:              card,
		InReplyTo:         buildLibraryReplyTarget(x.BuildPostReplyTarget(orig), string(site.X)),
		Origin:            buildLibraryOriginFromNested(x.BuildNestedOriginSummary(orig)),
		Unavailable:       orig.Unavailable || post.OriginUnavailable,
		UnavailableReason: firstNonEmpty(post.OriginUnavailableReason, orig.UnavailableReason),
	}
}

func xNeedsTier0MetadataBackfill(meta library.ItemMetadata, post *x.Post) bool {
	cp := meta
	if cp.Origin != nil {
		o := *cp.Origin
		cp.Origin = &o
	}
	if len(cp.Thread) > 0 {
		cp.Thread = append([]library.ItemThreadPart(nil), cp.Thread...)
	}
	return applyXTier0MetadataBackfill(&cp, post)
}

func applyXTier0MetadataBackfill(meta *library.ItemMetadata, post *x.Post) bool {
	if meta == nil || post == nil {
		return false
	}
	changed := false
	if meta.InReplyTo == nil {
		if rt := buildLibraryReplyTarget(x.BuildPostReplyTarget(post), string(site.X)); rt != nil {
			meta.InReplyTo = rt
			changed = true
		}
	}
	if len(meta.Links) == 0 {
		if links := siteLinksToLibraryLinks(x.BuildPostLinks(post)); len(links) > 0 {
			meta.Links = links
			changed = true
		}
	}
	if remoteOrigin := buildLibraryOriginFromXPost(post); remoteOrigin != nil {
		if meta.Origin == nil {
			meta.Origin = remoteOrigin
			changed = true
		} else {
			if meta.Origin.InReplyTo == nil && remoteOrigin.InReplyTo != nil {
				meta.Origin.InReplyTo = remoteOrigin.InReplyTo
				changed = true
			}
			if meta.Origin.Origin == nil && remoteOrigin.Origin != nil {
				meta.Origin.Origin = remoteOrigin.Origin
				changed = true
			}
			if len(meta.Origin.Links) == 0 && len(remoteOrigin.Links) > 0 {
				meta.Origin.Links = remoteOrigin.Links
				changed = true
			}
			if meta.Origin.Author.UniqueID == "" && remoteOrigin.Author.UniqueID != "" {
				meta.Origin.Author.UniqueID = remoteOrigin.Author.UniqueID
				changed = true
			}
		}
	}
	if len(meta.Thread) > 0 {
		remoteByID := make(map[string]*x.Post, 1+len(post.Thread)+len(post.ThreadAncestors))
		remoteByID[strings.TrimSpace(post.ID)] = post
		for i := range post.ThreadAncestors {
			tp := &post.ThreadAncestors[i]
			remoteByID[strings.TrimSpace(tp.ID)] = tp
		}
		for i := range post.Thread {
			tp := &post.Thread[i]
			remoteByID[strings.TrimSpace(tp.ID)] = tp
		}
		for i := range meta.Thread {
			tp, ok := remoteByID[strings.TrimSpace(meta.Thread[i].ID)]
			if !ok || tp == nil {
				continue
			}
			if len(meta.Thread[i].Links) == 0 {
				if links := siteLinksToLibraryLinks(x.BuildPostLinks(tp)); len(links) > 0 {
					meta.Thread[i].Links = links
					changed = true
				}
			}
			if meta.Thread[i].Origin == nil && strings.TrimSpace(tp.ID) != strings.TrimSpace(post.ID) {
				if orig := buildLibraryOriginFromXPost(tp); orig != nil {
					meta.Thread[i].Origin = orig
					changed = true
				}
			}
		}
	}
	if normLabel := meta.NormalizeDisplayTypeLabel(); normLabel != "" && normLabel != strings.TrimSpace(meta.TypeLabel) {
		meta.TypeLabel = normLabel
		changed = true
	}
	if meta.Status == "complete" && len(meta.Missing) == 0 && meta.CacheStandardVersion < library.XCacheStandardVersion {
		meta.CacheStandardVersion = library.XCacheStandardVersion
		changed = true
	}
	return changed
}

func hasMissingItem(missing []library.MissingRecord, item string) bool {
	for _, m := range missing {
		if m.Item == item {
			return true
		}
	}
	return false
}

func allMissingAreXUnrecoverable(missing []library.MissingRecord, remoteMedia []x.MediaItem) bool {
	if len(missing) == 0 {
		return false
	}
	hasRemoteHLS := false
	hasRemoteUnavailable := false
	hasRecoverableVideo := false
	for _, rm := range remoteMedia {
		if rm.Unavailable {
			hasRemoteUnavailable = true
		}
		if rm.HLSOnly {
			hasRemoteHLS = true
		}
		if (rm.Kind == x.MediaKindVideo || rm.Kind == x.MediaKindGIF) && !rm.HLSOnly && !rm.Unavailable && strings.TrimSpace(rm.VideoURL) != "" {
			hasRecoverableVideo = true
		}
	}
	for _, m := range missing {
		if strings.Contains(m.Reason, download.XHLSOnlyMissingReason) {
			if !hasRemoteHLS && hasRecoverableVideo {
				return false
			}
			continue
		}
		if hasRemoteUnavailable && strings.Contains(m.Reason, "该媒体") {
			continue
		}
		return false
	}
	return true
}

func xPostCardCoverURL(p *x.Post) string {
	if p == nil {
		return ""
	}
	if p.Card != nil && strings.TrimSpace(p.Card.CoverURL) != "" {
		return strings.TrimSpace(p.Card.CoverURL)
	}
	if p.IsRetweet && p.Retweeted != nil && !p.Retweeted.Unavailable && p.Retweeted.Card != nil && strings.TrimSpace(p.Retweeted.Card.CoverURL) != "" {
		return strings.TrimSpace(p.Retweeted.Card.CoverURL)
	}
	if p.Quoted != nil && !p.Quoted.Unavailable && p.Quoted.Card != nil && strings.TrimSpace(p.Quoted.Card.CoverURL) != "" {
		return strings.TrimSpace(p.Quoted.Card.CoverURL)
	}
	return ""
}

func xArticleHasAdditionalMedia(localArt *library.ItemArticle, remoteArt *x.Article) bool {
	if localArt == nil || remoteArt == nil {
		return false
	}
	if remoteArt.Cover != nil && strings.TrimSpace(localArt.CoverRel) == "" {
		return true
	}
	localImgBlocks := 0
	for _, blk := range localArt.Blocks {
		if strings.TrimSpace(blk.MediaRel) != "" {
			localImgBlocks++
		}
	}
	remoteImgBlocks := 0
	for _, blk := range remoteArt.Blocks {
		if blk.Image != nil {
			remoteImgBlocks++
		}
	}
	return remoteImgBlocks > localImgBlocks
}

func xPostHasValidDownloadableMedia(post *x.Post) bool {
	if post == nil {
		return false
	}
	items, singleVid, _ := post.EffectiveMediaWithOrigin()
	if singleVid != nil && !singleVid.HLSOnly && strings.TrimSpace(singleVid.VideoURL) != "" {
		return true
	}
	for _, m := range items {
		switch m.Kind {
		case x.MediaKindPhoto:
			if strings.TrimSpace(m.ImageURL) != "" || strings.TrimSpace(m.PublicPreviewURL) != "" {
				return true
			}
		case x.MediaKindGIF:
			if strings.TrimSpace(m.VideoURL) != "" {
				return true
			}
		case x.MediaKindVideo:
			if !m.HLSOnly && strings.TrimSpace(m.VideoURL) != "" {
				return true
			}
		}
	}
	return false
}

// 4. Bilibili dynamics 0-call list inspection.
func (b *Backend) inspectBilibiliCachedDynamic(d bilibili.DynamicItem, meta library.ItemMetadata, queueOrigin string) cachedInspectDecision {
	dec := b.inspectBilibiliCachedDynamicDeferred(d, meta, queueOrigin)
	if dec.postInspect != nil {
		dec.postInspect()
		dec.postInspect = nil
	}
	return dec
}

func (b *Backend) inspectBilibiliCachedDynamicDeferred(d bilibili.DynamicItem, meta library.ItemMetadata, queueOrigin string) (result cachedInspectDecision) {
	if meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked := false
	defer func() {
		result.qualityChecked = qualityChecked
		result = b.finalizeVersionReleasedInspectDecision(meta, result)
		result = b.finalizeDelayedQualityRecheckDecision(meta, queueOrigin, qualityChecked, result)
	}()
	if d.Degraded {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	if hasSnapshotMedia(meta, "orig.json") && d.Origin == nil {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked = true

	effImgs, effVids := effectiveBiliDynamicMedia(d)
	var remoteImgURLs []string
	var remoteAssets []string
	for _, v := range effVids {
		if tok := library.SanitizeMediaToken(v.BVID); tok != "" {
			remoteAssets = append(remoteAssets, tok)
		}
	}
	for _, img := range effImgs {
		remoteImgURLs = append(remoteImgURLs, img.URL)
		if tok := cleanBiliDynamicImgAssetToken(img.URL); tok != "" {
			remoteAssets = append(remoteAssets, tok)
		}
	}
	var remoteBVIDs []string
	for _, v := range effVids {
		if strings.TrimSpace(v.BVID) != "" {
			remoteBVIDs = append(remoteBVIDs, "video:"+strings.TrimSpace(v.BVID))
		}
	}

	fp := download.BilibiliDynamicConflictFingerprint(d.ID, remoteImgURLs, remoteBVIDs, d.Title, d.Text)
	originTag := firstNonEmpty(queueOrigin, "cache_queue")

	var postInspectActions []func()
	appendPostInspect := func(fn func()) {
		if fn != nil {
			postInspectActions = append(postInspectActions, fn)
		}
	}
	withPostInspect := func(dec cachedInspectDecision) cachedInspectDecision {
		if len(postInspectActions) == 1 {
			dec.postInspect = postInspectActions[0]
		} else if len(postInspectActions) > 1 {
			fns := postInspectActions
			dec.postInspect = func() {
				for _, fn := range fns {
					fn()
				}
			}
		}
		return dec
	}

	var localImgs []library.MediaFile
	for _, m := range meta.Media {
		if m.Role == "image" {
			localImgs = append(localImgs, m)
		}
	}

	if hasValidLocalCache(meta) {
		makeConflict := func(reasonKind, remoteSummary string) cachedInspectDecision {
			return cachedInspectDecision{
				action: inspectConflict,
				conflict: cacheConflictRecord{
					ItemKey:           meta.ItemKey,
					Site:              "bilibili",
					Kind:              "dynamic",
					TargetID:          d.ID,
					AuthorUID:         firstNonEmpty(strconvFormatPosInt64(d.Author.Mid), itemAuthorUIDString(meta)),
					AuthorName:        firstNonEmpty(d.Author.Name, meta.Author.Name),
					Title:             firstNonEmpty(d.Title, trimQueueSummaryTitle(d.Text), meta.Title, d.ID),
					Origin:            originTag,
					ReasonKind:        reasonKind,
					LocalSummary:      summarizeLocalItem(meta),
					RemoteSummary:     remoteSummary,
					RemoteFingerprint: fp,
				},
			}
		}

		localVideos, hadDupVideos := library.DedupeVideoRefs(meta.Videos)
		needSupersetEnrichment := false
		if isSafeBilibiliDynamicSupersetEnrichmentService(meta, localImgs, effImgs, remoteBVIDs) {
			needSupersetEnrichment = true
		} else if isSafeBilibiliDynamicPureDeletionService(localImgs, localVideos, effImgs, remoteBVIDs) {
			// DEC-102: Pure deletion (non-empty remote subset in order) keeps author-removed
			// local media intact without raising a conflict.
		} else {
			if len(effImgs) != len(localImgs) {
				return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站动态图片数量变更为 %d 张", len(effImgs)))
			}
			for i := range localImgs {
				if localImgs[i].Source != "" {
					lp := urlCleanPath(localImgs[i].Source)
					rp := urlCleanPath(effImgs[i].URL)
					if lp != "" && rp != "" && lp != rp {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站动态第 %02d 张图片已替换", i+1))
					}
				}
			}
			if !slices.Equal(localVideos, remoteBVIDs) && (len(localVideos) > 0 || len(remoteBVIDs) > 0) {
				return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站动态关联视频变更为 %d 个", len(remoteBVIDs)))
			}
		}
		titleChanged := strings.TrimSpace(d.Title) != "" && substantiveTextChanged(meta.Title, d.Title)
		if titleChanged && meta.CacheStandardVersion < library.BilibiliDynamicStandardVersion &&
			!substantiveTextChanged(meta.Text, d.Text) &&
			(strings.TrimSpace(meta.Title) == "" ||
				!substantiveTextChanged(meta.Title, meta.Text) ||
				download.LooksLikeTruncatedTextPrefix(meta.Title, meta.Text)) {
			// Legacy < v4 dynamics stored a fallback copy of desc.text in meta.Title when
			// major cards (e.g. MAJOR_TYPE_UGC_SEASON/COMMON/MUSIC/PGC/LIVE) were not parsed.
			// Newly extracting d.Title while d.Text is unchanged is safe enrichment, not an edit.
			titleChanged = false
		}
		if titleChanged || substantiveTextChanged(meta.Text, d.Text) {
			return makeConflict(ConflictReasonText, "源站动态标题或正文已修改")
		}
		if hadDupVideos && !needSupersetEnrichment {
			itemKeyCopy := meta.ItemKey
			hasPendingDup := b.conflicts != nil && b.conflicts.hasPendingBilibiliDupVideoConflictForItem(itemKeyCopy)
			meta.Videos = localVideos
			appendPostInspect(func() {
				if hasPendingDup {
					_, _ = b.reconcileLiveBilibiliDupVideosConflict(itemKeyCopy)
					return
				}
				b.cleanLocalBilibiliDupVideosMetadata(itemKeyCopy)
			})
		}
		if b.conflicts != nil && b.conflicts.hasPendingTextConflictForItem(meta.ItemKey) {
			itemKeyCopy := meta.ItemKey
			remoteLinks := extractSafeLinksFromDiffText(d.Text, "bilibili")
			appendPostInspect(func() {
				b.reconcileLiveLegacyTextConflict(itemKeyCopy, remoteLinks)
			})
		}
		if needSupersetEnrichment {
			return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
		}

		// (b) Missing orig.json snapshot on forward dynamic (DEC-096).
		if d.Origin != nil && !hasSnapshotMedia(meta, "orig.json") {
			return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
		}

		// (b) Path-aligned LivePhoto motion clip check (DEC-096).
		localByCleanPath := make(map[string]library.MediaFile, len(localImgs))
		localBySlot := make(map[int]library.MediaFile, len(localImgs))
		for _, mf := range localImgs {
			if cp := urlCleanPath(mf.Source); cp != "" {
				localByCleanPath[cp] = mf
			}
			if slot := parseDynamicImageSlotIndex(mf.Path); slot > 0 {
				localBySlot[slot] = mf
			}
		}
		for i, img := range effImgs {
			if strings.TrimSpace(img.LiveURL) == "" {
				continue
			}
			var matched library.MediaFile
			found := false
			if cp := urlCleanPath(img.URL); cp != "" {
				matched, found = localByCleanPath[cp]
			}
			if !found {
				matched, found = localBySlot[i+1]
			}
			if !found && i < len(localImgs) {
				matched = localImgs[i]
				found = true
			}
			if found && strings.TrimSpace(matched.Motion) == "" {
				return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
			}
		}

		// (b) Upgrade legacy @-suffixed or extension-mismatched dynamic images (< v4).
		if meta.CacheStandardVersion < library.BilibiliDynamicStandardVersion {
			for _, li := range localImgs {
				if download.BilibiliImageSlotNeedsUpgrade(meta.ItemDir, li.Path, li.Source) {
					return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
				}
			}
		}
	}

	if library.NeedsCompletion(meta) {
		return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
	}

	// (b) Linked video completeness / BilibiliVideoStandardVersion check (DEC-096).
	// Existing cached linked videos reuse probeBilibiliCachedVideo (0-PlayURL when at
	// ceiling, stamps vidMeta.RecheckedAt on deleted/upower-locked videos for Gate C
	// cooldown, and never downgrades an already-complete dynamic). Only uncached linked
	// videos fall back to EnqueueDynamicCache (with reusedListPlan: false).
	if len(effVids) > 0 && b != nil && b.lib != nil {
		now := time.Now().UTC()
		if b.queue != nil && b.queue.clock != nil {
			now = b.queue.clock.Now().UTC()
		}
		var probeVidMeta *library.ItemMetadata
		var probeVidRef bilibili.DynamicVideoRef
		needUncachedLinked := false
		for _, v := range effVids {
			bvid := strings.TrimSpace(v.BVID)
			if bvid == "" {
				continue
			}
			vidKey := library.CanonicalItemKey("bilibili", "video", bvid)
			vidMeta, exists, gErr := b.lib.GetItem(vidKey)
			if gErr != nil {
				continue
			}
			if !exists {
				if meta.CacheStandardVersion < library.BilibiliDynamicStandardVersion {
					needUncachedLinked = true
				}
				continue
			}
			if library.NeedsCompletion(vidMeta) {
				vmCopy := vidMeta
				probeVidMeta = &vmCopy
				probeVidRef = v
				break
			}
			if vidMeta.CacheStandardVersion < library.BilibiliVideoStandardVersion {
				lastChecked := latestCheckedTime(vidMeta.RecheckedAt, vidMeta.UpgradeCheckedAt)
				inCooldown := vidMeta.RecheckedStandardVersion >= library.BilibiliVideoStandardVersion &&
					!lastChecked.IsZero() && now.Sub(lastChecked) < bilibiliRecheckCooldown
				if !inCooldown {
					vmCopy := vidMeta
					probeVidMeta = &vmCopy
					probeVidRef = v
					break
				}
			}
		}
		if probeVidMeta != nil {
			vidMetaCopy := *probeVidMeta
			vidBVID := strings.TrimSpace(probeVidRef.BVID)
			vidTitle := firstNonEmpty(probeVidRef.Title, vidMetaCopy.Title, vidBVID)
			forMid := vidMetaCopy.Author.Mid
			if forMid <= 0 {
				forMid = d.Author.Mid
			}
			return withPostInspect(cachedInspectDecision{
				action: inspectProbePaced,
				enqueue: func(ctx context.Context) (queueEnqueued, error) {
					return b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{
						BVID:  vidBVID,
						Title: vidTitle,
					}, vidMetaCopy, queueOrigin, forMid)
				},
			})
		}
		if needUncachedLinked {
			dynCopy := d
			cleanID := strings.TrimSpace(dynCopy.ID)
			itemKey := library.CanonicalItemKey("bilibili", "dynamic", cleanID)
			title := trimQueueSummaryTitle(firstNonEmpty(dynCopy.Title, dynCopy.Text, cleanID))
			return withPostInspect(cachedInspectDecision{
				action: inspectEnqueue,
				enqueue: func(ctx context.Context) (queueEnqueued, error) {
					t, err := b.EnqueueDynamicCache(ctx, download.DynamicEnqueueRequest{
						DynamicID:         dynCopy.ID,
						Item:              &dynCopy,
						CacheLinkedVideos: true,
						Source:            "queue",
					})
					if err != nil {
						return queueEnqueued{}, err
					}
					return queueEnqueued{
						taskIDs:        []string{t.TaskID},
						itemKey:        firstNonEmpty(t.ItemKey, itemKey),
						title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, title, cleanID)),
						reusedListPlan: false,
					}, nil
				},
			})
		}
	}

	// Tier 0 lock-free metadata backfill: legacy inline links, AssetIDs, and
	// BilibiliDynamicStandardVersion.
	_, hasLegacyInline := cleanLegacyInlineLinksInItem(meta, nil)
	needTier0 := hasLegacyInline ||
		(len(meta.AssetIDs) == 0 && len(remoteAssets) > 0) ||
		(meta.Status == "complete" && len(meta.Missing) == 0 && meta.CacheStandardVersion < library.BilibiliDynamicStandardVersion)
	if needTier0 && b != nil && b.lib != nil && strings.TrimSpace(meta.ItemKey) != "" {
		itemKeyCopy := meta.ItemKey
		assetsCopy := append([]string(nil), remoteAssets...)
		remoteLinks := extractSafeLinksFromDiffText(d.Text, "bilibili")
		appendPostInspect(func() {
			fresh, ok, gErr := b.lib.GetItem(itemKeyCopy)
			if gErr != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
				return
			}
			changed := false
			if cleaned, hadLegacy := cleanLegacyInlineLinksInItem(fresh, remoteLinks); hadLegacy {
				fresh = cleaned
				changed = true
			}
			if len(fresh.AssetIDs) == 0 && len(assetsCopy) > 0 {
				fresh.AssetIDs = assetsCopy
				changed = true
			}
			if fresh.Status == "complete" && len(fresh.Missing) == 0 && fresh.CacheStandardVersion < library.BilibiliDynamicStandardVersion {
				fresh.CacheStandardVersion = library.BilibiliDynamicStandardVersion
				changed = true
			}
			if !changed {
				return
			}
			if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr == nil && b.events != nil {
				b.events.PublishSite(EventLibraryChanged, string(site.Bilibili), itemKeyCopy)
			}
		})
	}

	return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
}

func cleanBiliDynamicImgAssetToken(rawURL string) string {
	cleanPath := urlCleanPath(rawURL)
	if cleanPath == "" {
		return ""
	}
	base := path.Base(cleanPath)
	return library.SanitizeMediaToken(strings.TrimSuffix(base, path.Ext(base)))
}

func parseDynamicImageSlotIndex(relPath string) int {
	base := path.Base(strings.ReplaceAll(strings.TrimSpace(relPath), `\`, "/"))
	stem := strings.TrimSuffix(base, path.Ext(base))
	if stem == "" {
		return 0
	}
	digits := 0
	for digits < len(stem) && stem[digits] >= '0' && stem[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return 0
	}
	n, err := strconv.Atoi(stem[:digits])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func effectiveBiliDynamicMedia(d bilibili.DynamicItem) ([]bilibili.DynamicMedia, []bilibili.DynamicVideoRef) {
	imgs := append([]bilibili.DynamicMedia(nil), d.Images...)
	vids := append([]bilibili.DynamicVideoRef(nil), d.Videos...)
	for orig := d.Origin; orig != nil; orig = orig.Origin {
		imgs = append(imgs, orig.Images...)
		vids = append(vids, orig.Videos...)
	}
	seenImg := make(map[string]int, len(imgs))
	dedupImgs := make([]bilibili.DynamicMedia, 0, len(imgs))
	for _, img := range imgs {
		img.URL = bilibili.NormalizeImageURL(img.URL)
		key := urlCleanPath(img.URL)
		if key == "" {
			key = strings.TrimSpace(img.URL)
		}
		if key == "" {
			continue
		}
		if prevIdx, exists := seenImg[key]; exists {
			if dedupImgs[prevIdx].LiveURL == "" && img.LiveURL != "" {
				dedupImgs[prevIdx].LiveURL = img.LiveURL
			}
			if dedupImgs[prevIdx].Width == 0 && img.Width > 0 {
				dedupImgs[prevIdx].Width = img.Width
			}
			if dedupImgs[prevIdx].Height == 0 && img.Height > 0 {
				dedupImgs[prevIdx].Height = img.Height
			}
			if dedupImgs[prevIdx].SizeKB == 0 && img.SizeKB > 0 {
				dedupImgs[prevIdx].SizeKB = img.SizeKB
			}
			continue
		}
		seenImg[key] = len(dedupImgs)
		dedupImgs = append(dedupImgs, img)
	}
	seenVid := make(map[string]bool, len(vids))
	dedupVids := make([]bilibili.DynamicVideoRef, 0, len(vids))
	for _, v := range vids {
		bvid := strings.TrimSpace(v.BVID)
		if bvid != "" && !seenVid[bvid] {
			seenVid[bvid] = true
			dedupVids = append(dedupVids, v)
		}
	}
	return dedupImgs, dedupVids
}

func urlCleanPath(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && u.Path != "" {
		if at := strings.IndexByte(u.Path, '@'); at >= 0 {
			return u.Path[:at]
		}
		return u.Path
	}
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	if at := strings.IndexByte(trimmed, '@'); at >= 0 {
		trimmed = trimmed[:at]
	}
	return trimmed
}

func xPostHasArticleSignal(p *x.Post, depth int) bool {
	if p == nil || depth > 3 {
		return false
	}
	if (p.Card != nil && p.Card.Kind == x.CardKindArticle) ||
		(p.Article != nil && p.Article.HasFullContent()) {
		return true
	}
	return xPostHasArticleSignal(p.Retweeted, depth+1) || xPostHasArticleSignal(p.Quoted, depth+1)
}

func metaOriginHasArticleCard(orig *library.ItemOrigin, depth int) bool {
	if orig == nil || depth > 4 {
		return false
	}
	if orig.Card != nil && strings.EqualFold(strings.TrimSpace(orig.Card.Kind), "article") {
		return true
	}
	return metaOriginHasArticleCard(orig.Origin, depth+1)
}

func isSafeDouyinSupersetEnrichment(meta library.ItemMetadata, detail douyin.WorkDetail) bool {
	if len(meta.NotePages) == 0 {
		return !hasValidLocalMedia(meta) && len(detail.Pages) > 0
	}
	if len(detail.Pages) <= len(meta.NotePages) {
		return false
	}
	rIdx := 0
	for i, lp := range meta.NotePages {
		lID := library.NotePageMediaID(meta, i)
		localKind := normalizeStoredNotePageKind(lp.Kind, lp.GIF)
		matched := false
		for rIdx < len(detail.Pages) {
			dp := detail.Pages[rIdx]
			rIdx++
			remoteKind := normalizeStoredNotePageKind(dp.Kind, false)
			kindOK := localKind == remoteKind || localKind == "unknown" || remoteKind == "unknown" ||
				(localKind == "image" && remoteKind == "motion")
			if !kindOK {
				continue
			}
			rID := douyinPageMediaID(dp)
			if lID != "" {
				if library.MediaIDsMatch("douyin", lID, rID, douyinPageRemoteURLs(dp)...) {
					matched = true
					break
				}
				continue
			}
			if rID != "" {
				continue
			}
			if localKind == "video" && lp.Duration > 0 && dp.VideoStream != nil && dp.VideoStream.DurationSec > 0 && !durationDiffExceeds(lp.Duration, dp.VideoStream.DurationSec) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func matchDouyinPureDeletionService(meta library.ItemMetadata, detail douyin.WorkDetail) ([]int, bool) {
	if len(meta.NotePages) == 0 || len(detail.Pages) == 0 || len(detail.Pages) >= len(meta.NotePages) {
		return nil, false
	}
	matched := make([]int, len(detail.Pages))
	lIdx := 0
	for r, dp := range detail.Pages {
		remoteKind := normalizeStoredNotePageKind(dp.Kind, false)
		rID := douyinPageMediaID(dp)
		remURLs := douyinPageRemoteURLs(dp)
		found := false
		for lIdx < len(meta.NotePages) {
			cur := lIdx
			lp := meta.NotePages[cur]
			lIdx++
			localKind := normalizeStoredNotePageKind(lp.Kind, lp.GIF)
			kindOK := localKind == remoteKind || localKind == "unknown" || remoteKind == "unknown" ||
				(localKind == "image" && remoteKind == "motion") || (localKind == "motion" && remoteKind == "image")
			if !kindOK {
				continue
			}
			lID := library.NotePageMediaID(meta, cur)
			if lID != "" {
				if library.MediaIDsMatch("douyin", lID, rID, remURLs...) {
					matched[r] = cur
					found = true
					break
				}
				continue
			}
			if rID != "" {
				continue
			}
			if localKind == "video" && lp.Duration > 0 && dp.VideoStream != nil && dp.VideoStream.DurationSec > 0 && !durationDiffExceeds(lp.Duration, dp.VideoStream.DurationSec) {
				matched[r] = cur
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return matched, true
}

func isSafeWeiboSupersetEnrichment(meta library.ItemMetadata, post weibo.Post, images []weibo.ImageAsset, singleVideo *weibo.VideoAsset, remoteSingleVid bool) bool {
	localSingleVid := meta.DouyinVideo != nil && len(meta.NotePages) == 0
	if !localSingleVid && len(meta.NotePages) == 0 && !hasValidLocalMedia(meta) {
		return remoteSingleVid || len(images) > 0
	}
	if localSingleVid && !remoteSingleVid && len(images) > 1 {
		localOID := metaVideoMediaID(meta)
		for _, img := range images {
			if img.Kind != weibo.MediaKindVideo {
				continue
			}
			remoteID := weiboImageMediaID(img)
			if localOID != "" {
				if library.MediaIDsMatch("weibo", localOID, remoteID) {
					return true
				}
				continue
			}
			if remoteID != "" {
				continue
			}
			if meta.Duration > 0 && img.VideoStream != nil && img.VideoStream.DurationSec > 0 && !durationDiffExceeds(meta.Duration, img.VideoStream.DurationSec) {
				return true
			}
		}
		return false
	}
	if localSingleVid || remoteSingleVid || len(meta.NotePages) == 0 || len(images) <= len(meta.NotePages) {
		return false
	}
	rIdx := 0
	for i, lp := range meta.NotePages {
		lID := library.NotePageMediaID(meta, i)
		localIsVid := normalizeStoredNotePageKind(lp.Kind, lp.GIF) == "video"
		matched := false
		for rIdx < len(images) {
			img := images[rIdx]
			rIdx++
			remoteIsVid := img.Kind == weibo.MediaKindVideo
			if localIsVid != remoteIsVid {
				continue
			}
			rID := weiboImageMediaID(img)
			if lID != "" {
				if library.MediaIDsMatch("weibo", lID, rID, img.URL) {
					matched = true
					break
				}
				continue
			}
			if rID != "" {
				continue
			}
			if localIsVid && lp.Duration > 0 && img.VideoStream != nil && img.VideoStream.DurationSec > 0 && !durationDiffExceeds(lp.Duration, img.VideoStream.DurationSec) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func matchWeiboPureDeletionService(meta library.ItemMetadata, images []weibo.ImageAsset, singleVideo *weibo.VideoAsset, remoteSingleVid bool) ([]int, bool) {
	if len(meta.NotePages) == 0 {
		return nil, false
	}
	if remoteSingleVid && singleVideo != nil && len(meta.NotePages) > 1 {
		remoteOID := library.SanitizeMediaToken(singleVideo.ObjectID)
		for i, lp := range meta.NotePages {
			if normalizeStoredNotePageKind(lp.Kind, lp.GIF) != "video" {
				continue
			}
			lID := library.NotePageMediaID(meta, i)
			if lID != "" {
				if library.MediaIDsMatch("weibo", lID, remoteOID) {
					return []int{i}, true
				}
				continue
			}
			if remoteOID != "" {
				continue
			}
			if lp.Duration > 0 && singleVideo.DurationSec > 0 && !durationDiffExceeds(lp.Duration, singleVideo.DurationSec) {
				return []int{i}, true
			}
		}
		return nil, false
	}
	if remoteSingleVid || len(images) == 0 || len(images) >= len(meta.NotePages) {
		return nil, false
	}
	matched := make([]int, len(images))
	lIdx := 0
	for r, img := range images {
		remoteIsVid := img.Kind == weibo.MediaKindVideo
		rID := weiboImageMediaID(img)
		found := false
		for lIdx < len(meta.NotePages) {
			cur := lIdx
			lp := meta.NotePages[cur]
			lIdx++
			localIsVid := normalizeStoredNotePageKind(lp.Kind, lp.GIF) == "video"
			if localIsVid != remoteIsVid {
				continue
			}
			lID := library.NotePageMediaID(meta, cur)
			if lID != "" {
				if library.MediaIDsMatch("weibo", lID, rID, img.URL) {
					matched[r] = cur
					found = true
					break
				}
				continue
			}
			if rID != "" {
				continue
			}
			if localIsVid && lp.Duration > 0 && img.VideoStream != nil && img.VideoStream.DurationSec > 0 && !durationDiffExceeds(lp.Duration, img.VideoStream.DurationSec) {
				matched[r] = cur
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return matched, true
}

func isSafeXSupersetEnrichment(meta library.ItemMetadata, localComparePages []library.NotePageRecord, localSingleVid bool, mediaItems []x.MediaItem, singleVideo *x.MediaItem, remoteSingleVid bool, hasRemoteArticle bool) bool {
	if !localSingleVid && len(localComparePages) == 0 && (!hasValidLocalMedia(meta) || (meta.Article != nil && hasRemoteArticle)) {
		return remoteSingleVid || len(mediaItems) > 0
	}
	if localSingleVid && !remoteSingleVid && len(mediaItems) > 1 {
		localKey := metaVideoMediaID(meta)
		for _, rm := range mediaItems {
			if rm.Kind != x.MediaKindVideo || rm.GIF {
				continue
			}
			remoteKey := library.SanitizeMediaToken(rm.MediaKey)
			if localKey != "" {
				if library.MediaIDsMatch("x", localKey, remoteKey, xMediaItemRemoteURLs(rm)...) {
					return true
				}
				continue
			}
			if remoteKey != "" {
				continue
			}
			if meta.Duration > 0 && rm.DurationSec > 0 && !durationDiffExceeds(meta.Duration, rm.DurationSec) {
				return true
			}
		}
		return false
	}
	if localSingleVid || remoteSingleVid || len(localComparePages) == 0 || len(mediaItems) <= len(localComparePages) {
		return false
	}
	rIdx := 0
	for i, lp := range localComparePages {
		lID := library.SanitizeMediaToken(lp.MediaID)
		if lID == "" && i < len(meta.AssetIDs) {
			lID = library.SanitizeMediaToken(meta.AssetIDs[i])
		}
		localKind := normalizeStoredNotePageKind(lp.Kind, lp.GIF)
		matched := false
		for rIdx < len(mediaItems) {
			rm := mediaItems[rIdx]
			rIdx++
			remoteKind := "image"
			if rm.GIF || rm.Kind == x.MediaKindGIF {
				remoteKind = "gif"
			} else if rm.Kind == x.MediaKindVideo {
				remoteKind = "video"
			}
			if localKind != remoteKind {
				continue
			}
			rID := library.SanitizeMediaToken(rm.MediaKey)
			if lID != "" {
				if library.MediaIDsMatch("x", lID, rID, xMediaItemRemoteURLs(rm)...) {
					matched = true
					break
				}
				continue
			}
			if rID != "" {
				continue
			}
			if localKind == "video" && lp.Duration > 0 && rm.DurationSec > 0 && !durationDiffExceeds(lp.Duration, rm.DurationSec) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func matchXPureDeletionService(meta library.ItemMetadata, localComparePages []library.NotePageRecord, localSingleVid bool, mediaItems []x.MediaItem, singleVideo *x.MediaItem, remoteSingleVid bool) ([]int, bool) {
	if localSingleVid || len(localComparePages) == 0 {
		return nil, false
	}
	if remoteSingleVid && singleVideo != nil && len(localComparePages) > 1 {
		remoteKey := library.SanitizeMediaToken(singleVideo.MediaKey)
		remURLs := xMediaItemRemoteURLs(*singleVideo)
		for i, lp := range localComparePages {
			if normalizeStoredNotePageKind(lp.Kind, lp.GIF) != "video" {
				continue
			}
			lID := library.SanitizeMediaToken(lp.MediaID)
			if lID == "" && i < len(meta.AssetIDs) {
				lID = library.SanitizeMediaToken(meta.AssetIDs[i])
			}
			if lID != "" {
				if library.MediaIDsMatch("x", lID, remoteKey, remURLs...) {
					return []int{i}, true
				}
				continue
			}
			if remoteKey != "" {
				continue
			}
			if lp.Duration > 0 && singleVideo.DurationSec > 0 && !durationDiffExceeds(lp.Duration, singleVideo.DurationSec) {
				return []int{i}, true
			}
		}
		return nil, false
	}
	if remoteSingleVid || len(mediaItems) == 0 || len(mediaItems) >= len(localComparePages) {
		return nil, false
	}
	matched := make([]int, len(mediaItems))
	lIdx := 0
	for r, rm := range mediaItems {
		remoteKind := "image"
		if rm.GIF || rm.Kind == x.MediaKindGIF {
			remoteKind = "gif"
		} else if rm.Kind == x.MediaKindVideo {
			remoteKind = "video"
		}
		rID := library.SanitizeMediaToken(rm.MediaKey)
		remURLs := xMediaItemRemoteURLs(rm)
		found := false
		for lIdx < len(localComparePages) {
			cur := lIdx
			lp := localComparePages[cur]
			lIdx++
			localKind := normalizeStoredNotePageKind(lp.Kind, lp.GIF)
			if localKind != remoteKind {
				continue
			}
			lID := library.SanitizeMediaToken(lp.MediaID)
			if lID == "" && cur < len(meta.AssetIDs) {
				lID = library.SanitizeMediaToken(meta.AssetIDs[cur])
			}
			if lID != "" {
				if library.MediaIDsMatch("x", lID, rID, remURLs...) {
					matched[r] = cur
					found = true
					break
				}
				continue
			}
			if rID != "" {
				continue
			}
			if localKind == "video" && lp.Duration > 0 && rm.DurationSec > 0 && !durationDiffExceeds(lp.Duration, rm.DurationSec) {
				matched[r] = cur
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	return matched, true
}

func isSafeBilibiliDynamicSupersetEnrichmentService(meta library.ItemMetadata, localImgs []library.MediaFile, effImgs []bilibili.DynamicMedia, remoteBVIDs []string) bool {
	localVideos, _ := library.DedupeVideoRefs(meta.Videos)
	if len(effImgs) < len(localImgs) || len(remoteBVIDs) < len(localVideos) {
		return false
	}
	if len(effImgs) == len(localImgs) && len(remoteBVIDs) == len(localVideos) {
		return false
	}
	rIdx := 0
	for _, li := range localImgs {
		lp := urlCleanPath(li.Source)
		if lp == "" {
			return false
		}
		matched := false
		for rIdx < len(effImgs) {
			rp := urlCleanPath(effImgs[rIdx].URL)
			rIdx++
			if rp != "" && rp == lp {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	vIdx := 0
	for _, lv := range localVideos {
		matched := false
		for vIdx < len(remoteBVIDs) {
			rv := remoteBVIDs[vIdx]
			vIdx++
			if rv == lv {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func isSafeBilibiliDynamicPureDeletionService(localImgs []library.MediaFile, localVideos []string, effImgs []bilibili.DynamicMedia, remoteBVIDs []string) bool {
	if len(effImgs)+len(remoteBVIDs) == 0 {
		return false
	}
	if len(effImgs) > len(localImgs) || len(remoteBVIDs) > len(localVideos) {
		return false
	}
	if len(effImgs) == len(localImgs) && len(remoteBVIDs) == len(localVideos) {
		return false
	}
	lIdx := 0
	for _, ri := range effImgs {
		rp := urlCleanPath(ri.URL)
		if rp == "" {
			return false
		}
		matched := false
		for lIdx < len(localImgs) {
			lp := urlCleanPath(localImgs[lIdx].Source)
			lIdx++
			if lp != "" && lp == rp {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	lvIdx := 0
	for _, rv := range remoteBVIDs {
		matched := false
		for lvIdx < len(localVideos) {
			lv := localVideos[lvIdx]
			lvIdx++
			if lv == rv {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func strconvFormatPosInt64(v int64) string {
	if v <= 0 {
		return ""
	}
	return strconv.FormatInt(v, 10)
}

func firstPositiveInt(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

// 5. Bilibili videos 3-Gate Filter (Gate A list diff, Gate B standard/ceiling skip, Gate C 7d cooldown + paced probe).
func (b *Backend) inspectBilibiliCachedVideo(v bilibili.UserVideoItem, meta library.ItemMetadata, queueOrigin string, forMid int64) (result cachedInspectDecision) {
	if meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	defer func() {
		result = b.finalizeVersionReleasedInspectDecision(meta, result)
	}()
	now := time.Now().UTC()
	if b != nil && b.queue != nil && b.queue.clock != nil {
		now = b.queue.clock.Now().UTC()
	}

	probeFn := func(ctx context.Context) (queueEnqueued, error) {
		return b.probeBilibiliCachedVideo(ctx, v, meta, queueOrigin, forMid)
	}

	if library.NeedsCompletion(meta) {
		return cachedInspectDecision{
			action:  inspectProbePaced,
			enqueue: probeFn,
		}
	}

	// Gate A (0-call list diff): Title, Description, or |DurationSec - meta.Duration| > 2 changed -> probe immediately!
	// If local intentionally retained author-removed parts (DEC-102: RemotePartCount < len(Parts))
	// and has already been rechecked under the current standard, ignore shorter remote total duration
	// so the 7-day Gate C cooldown still governs repeat sweeps.
	titleChanged := strings.TrimSpace(v.Title) != "" &&
		!library.IsPlaceholderMetadataText("bilibili", meta.RawID, v.Title, false) &&
		!library.LooksLikeTruncatedTextPrefix(v.Title, meta.Title) &&
		substantiveTextChanged(meta.Title, v.Title)
	descChanged := strings.TrimSpace(v.Description) != "" &&
		!library.IsPlaceholderMetadataText("bilibili", meta.RawID, v.Description, true) &&
		!library.LooksLikeTruncatedTextPrefix(v.Description, meta.Desc) &&
		substantiveTextChanged(meta.Desc, v.Description)
	hasRetainedRemovedParts := meta.RemotePartCount > 0 && meta.RemotePartCount < len(meta.Parts) &&
		meta.RecheckedStandardVersion >= library.BilibiliVideoStandardVersion
	durChanged := v.DurationSec > 0 && meta.Duration > 0 && absInt(v.DurationSec-meta.Duration) > 2 &&
		!(hasRetainedRemovedParts && v.DurationSec < meta.Duration)
	if titleChanged || descChanged || durChanged {
		return cachedInspectDecision{
			action:  inspectProbePaced,
			enqueue: probeFn,
		}
	}

	// Gate B (site cacheStandardVersion + quality ceiling + extras check): 0 calls!
	var dlCfg settings.DownloadSettings
	if b != nil && b.settings != nil {
		dlCfg = b.settings.Get().Download
	}
	if meta.Status == "complete" &&
		!library.NeedsCompletion(meta) &&
		!meta.UpgradeAvailable &&
		meta.CacheStandardVersion >= library.BilibiliVideoStandardVersion &&
		bilibiliVideoAtCeiling(meta, dlCfg, now) {
		probedAfter72h := meta.PubTs > 0 && library.BilibiliAllPartsProbedAfterPublishWindow(meta)
		return b.finalizeDelayedQualityRecheckDecision(meta, queueOrigin, probedAfter72h, cachedInspectDecision{action: inspectSkipNoOp})
	}

	// Gate C (7-day RecheckedAt / UpgradeCheckedAt cooldown + cache-queue pacing):
	// Also prevents infinite re-probing of deleted, unavailable, or downgraded videos.
	// Never hide legacy < targetStd items behind a cooldown recorded under an older standard.
	if !meta.UpgradeAvailable &&
		(meta.CacheStandardVersion >= library.BilibiliVideoStandardVersion ||
			meta.RecheckedStandardVersion >= library.BilibiliVideoStandardVersion) {
		lastChecked := latestCheckedTime(meta.RecheckedAt, meta.UpgradeCheckedAt)
		if !lastChecked.IsZero() && now.Sub(lastChecked) < bilibiliRecheckCooldown {
			return cachedInspectDecision{action: inspectSkipNoOp}
		}
	}

	return cachedInspectDecision{
		action:  inspectProbePaced,
		enqueue: probeFn,
	}
}

func bilibiliVideoAtCeiling(meta library.ItemMetadata, dlCfg settings.DownloadSettings, now time.Time) bool {
	return bilibiliVideoStreamsAtCeiling(meta, dlCfg, now) && bilibiliVideoExtrasSatisfied(meta, dlCfg)
}

func bilibiliPartStreamAtCeiling(part library.VideoPartRecord, dlCfg settings.DownloadSettings) bool {
	return bilibiliPartStreamAtCeilingForPubTs(0, part, dlCfg)
}

func bilibiliPartStreamAtCeilingForPubTs(pubTs int64, part library.VideoPartRecord, dlCfg settings.DownloadSettings) bool {
	if part.Available.Downgraded {
		return false
	}
	if !library.BilibiliPartProbedAfterPublishWindow(pubTs, part) {
		return false
	}
	capQn := parseBilibiliQualityCap(dlCfg.VideoQuality)
	if bilibili.AdvertisedQualityExceedsLocal(
		part.Available.AcceptQuality, part.Available.Returned,
		part.Video.Quality, part.Video.Width, part.Video.Height, capQn,
	) {
		return false
	}
	effectiveTarget := 0
	if part.Available.BestVideo > 0 {
		effectiveTarget = bilibili.BestReturnedQnForCap(part.Available.BestVideo, part.Available.Returned, capQn)
		if effectiveTarget > 0 && bilibili.CompareVideoQualityToTarget(
			part.Video.Quality, part.Video.Width, part.Video.Height,
			effectiveTarget, part.Available.Returned,
		) < 0 {
			return false
		}
	}
	// DEC-096: Never treat 116 (1080P60) as an unconditional ceiling when user
	// configured "best" / 4K / 8K and BestVideo has not been probed.
	atVideoCeiling := bilibili.VideoAtUnprobedCapCeiling(part.Video.Quality, part.Video.Width, part.Video.Height, capQn) ||
		(part.Available.ProbedAt != "" && part.Available.BestVideo > 0 &&
			(effectiveTarget <= 0 || bilibili.CompareVideoQualityToTarget(
				part.Video.Quality, part.Video.Width, part.Video.Height,
				effectiveTarget, part.Available.Returned,
			) >= 0))
	if !atVideoCeiling {
		return false
	}
	// Check audio preferences against probed audio capabilities (Hi-Res 30251 / Dolby 30250).
	if dlCfg.PreferLosslessAudio && part.Available.HasFlac && part.Audio.Quality != 30251 {
		return false
	}
	if dlCfg.PreferDolbyAudio && !(dlCfg.PreferLosslessAudio && part.Available.HasFlac) && part.Available.HasDolby && part.Audio.Quality != 30250 {
		return false
	}
	if part.Available.BestAudio > 0 {
		desiredAudio := part.Available.BestAudio
		if desiredAudio == 30251 && !dlCfg.PreferLosslessAudio {
			if dlCfg.PreferDolbyAudio && part.Available.HasDolby {
				desiredAudio = 30250
			} else {
				desiredAudio = 30280
			}
		} else if desiredAudio == 30250 && !dlCfg.PreferDolbyAudio {
			desiredAudio = 30280
		}
		if biliAudioPriority(part.Audio.Quality) < biliAudioPriority(desiredAudio) {
			return false
		}
	}
	return true
}

func bilibiliVideoStreamsAtCeiling(meta library.ItemMetadata, dlCfg settings.DownloadSettings, _ time.Time) bool {
	if len(meta.Parts) == 0 {
		return false
	}
	for _, part := range meta.Parts {
		if !bilibiliPartStreamAtCeilingForPubTs(meta.PubTs, part, dlCfg) {
			return false
		}
	}
	return true
}

func bilibiliVideoCoverNeedsUpgrade(meta library.ItemMetadata) bool {
	if meta.CacheStandardVersion >= library.BilibiliVideoStandardVersion {
		return false
	}
	for _, mf := range meta.Media {
		if mf.Role != "cover" {
			continue
		}
		if download.BilibiliImageSlotNeedsUpgrade(meta.ItemDir, mf.Path, mf.Source) {
			return true
		}
	}
	return false
}

func bilibiliVideoExtrasSatisfied(meta library.ItemMetadata, dlCfg settings.DownloadSettings) bool {
	if len(meta.Parts) == 0 {
		return false
	}
	if dlCfg.SaveCover && (!hasMediaRole(meta.Media, "cover") || bilibiliVideoCoverNeedsUpgrade(meta)) {
		return false
	}
	if dlCfg.MultiPart != "first" && meta.RemotePartCount > 0 && len(meta.Parts) < meta.RemotePartCount {
		return false
	}
	for _, part := range meta.Parts {
		if dlCfg.SaveDanmaku && (strings.TrimSpace(part.Danmaku) == "" || part.DanmakuState != "saved") {
			return false
		}
		if dlCfg.SaveSubtitles {
			if part.SubtitleState != "saved" {
				return false
			}
			if dlCfg.IncludeAI && !part.SubtitleIncludesAI {
				return false
			}
		}
	}
	return true
}

func latestCheckedTime(vals ...string) time.Time {
	var best time.Time
	for _, raw := range vals {
		if t, err := time.Parse(time.RFC3339, strings.TrimSpace(raw)); err == nil {
			if best.IsZero() || t.After(best) {
				best = t
			}
		}
	}
	return best
}

func biliAudioPriority(id int) int {
	switch id {
	case 30251:
		return 50
	case 30250:
		return 40
	case 30280:
		return 30
	case 30232:
		return 20
	case 30216:
		return 10
	default:
		return 0
	}
}

func (b *Backend) probeBilibiliCachedVideo(
	ctx context.Context,
	v bilibili.UserVideoItem,
	meta library.ItemMetadata,
	queueOrigin string,
	forMid int64,
) (queueEnqueued, error) {
	bvid := strings.TrimSpace(firstNonEmpty(v.BVID, meta.RawID))
	itemKey := firstNonEmpty(meta.ItemKey, library.CanonicalItemKey("bilibili", "video", bvid))
	if meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() || library.IsSyntheticLocalID(bvid) || library.IsAutoRecheckSkipped(meta) {
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}
	probeCtx := ctx
	if !site.IsManualProbe(ctx) && site.AutomaticRequestSource(ctx) == "" {
		probeCtx = site.WithAutomaticRequests(ctx, "cache_queue")
	}

	now := time.Now().UTC()
	if b.queue != nil && b.queue.clock != nil {
		now = b.queue.clock.Now().UTC()
	}
	nowStr := now.Format(time.RFC3339)

	// Record RecheckedAt (without touching Status, media, or CacheStandardVersion)
	// when remote is deleted/unavailable/forbidden/downgraded so Gate C 7-day
	// cooldown prevents infinite re-probing loops (DEC-096).
	stampRecheckedOnly := func() {
		if b == nil || b.lib == nil {
			return
		}
		fresh, ok, gErr := b.lib.GetItem(itemKey)
		if gErr != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
			return
		}
		fresh.RecheckedAt = nowStr
		fresh.UpgradeCheckedAt = nowStr
		if isQualityRecheckOrigin(queueOrigin) || shouldStampQualityRecheckedAt(fresh, now) {
			fresh.QualityRecheckedAt = nowStr
		}
		if fresh.RecheckedStandardVersion < library.BilibiliVideoStandardVersion {
			fresh.RecheckedStandardVersion = library.BilibiliVideoStandardVersion
		}
		if library.IsAutoRecheckVersionReleased(fresh) && fresh.SkipAutoRecheckVersion < library.BilibiliVideoStandardVersion {
			fresh.SkipAutoRecheckVersion = library.BilibiliVideoStandardVersion
		}
		_, _ = b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh)
	}

	vd, err := b.bili.VideoDetail(probeCtx, bvid)
	if err != nil {
		isBlockedOrForbidden := bilibili.IsKind(err, bilibili.ErrKindForbidden) ||
			site.IsKind(err, site.ErrKindForbidden) ||
			site.IsKind(err, site.ErrKindBlocked)
		if bilibili.IsKind(err, bilibili.ErrKindUnavailable) ||
			site.IsKind(err, site.ErrKindUnavailable) ||
			isBlockedOrForbidden {
			// (c) Remote deleted / unavailable -> preserve local V1 untouched & arm Gate C cooldown!
			stampRecheckedOnly()
			return queueEnqueued{itemKey: itemKey, probedNoTask: true, probeRejected: isBlockedOrForbidden}, nil
		}
		return queueEnqueued{}, err
	}
	if len(vd.Pages) == 0 || vd.IsUpowerLocked() {
		stampRecheckedOnly()
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}

	// Build structural fingerprint and compare cached parts' CIDs & ordering (DEC-102).
	remoteByPage := make(map[int]bilibili.VideoPage, len(vd.Pages))
	remoteByCID := make(map[int64]bilibili.VideoPage, len(vd.Pages))
	remoteCIDPage := make(map[int64]int, len(vd.Pages))
	sortedRemote := append([]bilibili.VideoPage(nil), vd.Pages...)
	sort.Slice(sortedRemote, func(i, j int) bool { return sortedRemote[i].Page < sortedRemote[j].Page })
	for _, pg := range sortedRemote {
		remoteByPage[pg.Page] = pg
		if pg.CID > 0 {
			remoteByCID[pg.CID] = pg
			remoteCIDPage[pg.CID] = pg.Page
		}
	}
	fp := download.BilibiliVideoConflictFingerprint(bvid, vd.Pages, vd.Title, vd.Desc)

	cachedPages := make(map[int]bool, len(meta.Parts))
	cachedCIDs := make(map[int64]bool, len(meta.Parts))
	var localWithCID []library.VideoPartRecord
	for _, lp := range meta.Parts {
		if lp.Page > 0 && strings.TrimSpace(lp.File) != "" {
			cachedPages[lp.Page] = true
		}
		if lp.CID > 0 && strings.TrimSpace(lp.File) != "" {
			cachedCIDs[lp.CID] = true
		}
		if lp.CID > 0 {
			localWithCID = append(localWithCID, lp)
		}
	}
	sort.Slice(localWithCID, func(i, j int) bool { return localWithCID[i].Page < localWithCID[j].Page })

	var conflictSummary string
	if len(localWithCID) > 0 {
		// Check pure addition / exact match (Local ⊆ Remote at matching page slots, unchanged durations).
		// Requiring rp.Page == lp.Page prevents a prepended new part from silently shifting existing
		// P01..PN numbers out of order against local Pxx.mp4 / Pxx.danmaku.xml files.
		localSubsetRemote := false
		if len(localWithCID) <= len(sortedRemote) {
			ok := true
			for _, lp := range localWithCID {
				rp, existsAtPage := remoteByPage[lp.Page]
				if !existsAtPage || rp.CID != lp.CID {
					ok = false
					break
				}
				if lp.Duration > 0 && rp.Duration > 0 && durationDiffExceeds(lp.Duration, rp.Duration) {
					conflictSummary = fmt.Sprintf("源站 P%02d 时长变更为 %d 秒（原 %d 秒）", lp.Page, rp.Duration, lp.Duration)
					ok = false
					break
				}
			}
			localSubsetRemote = ok && conflictSummary == ""
		}

		// Check pure deletion (Remote ⊂ Local in order, non-empty remote, unchanged durations).
		remoteSubsetLocal := false
		if !localSubsetRemote && conflictSummary == "" && len(sortedRemote) > 0 && len(sortedRemote) < len(localWithCID) {
			lIdx := 0
			ok := true
			for _, rp := range sortedRemote {
				if rp.CID <= 0 {
					ok = false
					break
				}
				found := false
				for lIdx < len(localWithCID) {
					lp := localWithCID[lIdx]
					lIdx++
					if lp.CID == rp.CID {
						if lp.Duration > 0 && rp.Duration > 0 && durationDiffExceeds(lp.Duration, rp.Duration) {
							conflictSummary = fmt.Sprintf("源站 P%02d 时长变更为 %d 秒（原 %d 秒）", lp.Page, rp.Duration, lp.Duration)
							ok = false
							break
						}
						found = true
						break
					}
				}
				if !found || conflictSummary != "" {
					ok = false
					break
				}
			}
			remoteSubsetLocal = ok && conflictSummary == ""
		}

		if !localSubsetRemote && !remoteSubsetLocal && conflictSummary == "" {
			for _, lp := range localWithCID {
				if rp, ok := remoteByCID[lp.CID]; ok && lp.Duration > 0 && rp.Duration > 0 && durationDiffExceeds(lp.Duration, rp.Duration) {
					conflictSummary = fmt.Sprintf("源站 P%02d 时长变更为 %d 秒（原 %d 秒）", lp.Page, rp.Duration, lp.Duration)
					break
				}
			}
			if conflictSummary == "" {
				for _, lp := range localWithCID {
					rp, ok := remoteByPage[lp.Page]
					if ok && rp.CID != lp.CID {
						if movedPage, existsElsewhere := remoteCIDPage[lp.CID]; existsElsewhere {
							conflictSummary = fmt.Sprintf("源站分P顺序已调整（原 P%02d 移至 P%02d，当前共 %dP）", lp.Page, movedPage, len(vd.Pages))
						} else {
							conflictSummary = fmt.Sprintf("源站 P%02d 视频源已更换（CID 已变更，当前共 %dP）", lp.Page, len(vd.Pages))
						}
						break
					}
				}
			}
			if conflictSummary == "" {
				conflictSummary = fmt.Sprintf("源站分P内容或顺序已变更（当前共 %dP）", len(vd.Pages))
			}
		}
	}

	if conflictSummary != "" {
		// (d) Changed / removed / reordered CID -> record conflict in cache-conflicts.json without touching V1!
		var via *library.ItemVia
		if meta.Via != nil {
			cp := *meta.Via
			via = &cp
		}
		rec := cacheConflictRecord{
			ItemKey:           itemKey,
			Site:              "bilibili",
			Kind:              "video",
			TargetID:          bvid,
			AuthorUID:         firstNonEmpty(strconvFormatPosInt64(vd.Author.Mid), itemAuthorUIDString(meta)),
			AuthorName:        firstNonEmpty(vd.Author.Name, meta.Author.Name),
			Title:             firstNonEmpty(vd.Title, meta.Title, bvid),
			Origin:            firstNonEmpty(queueOrigin, "cache_queue"),
			ReasonKind:        ConflictReasonParts,
			LocalSummary:      summarizeLocalItem(meta),
			RemoteSummary:     conflictSummary,
			RemoteFingerprint: fp,
			Via:               via,
		}
		if b.conflicts != nil {
			if saved, changed, cErr := b.conflicts.recordOrUpdate(rec); cErr == nil && changed && b.events != nil {
				b.events.PublishSite(EventCacheConflictsChanged, saved.Site, saved.ItemKey)
			}
		}
		b.advanceVersionReleasedSkipAutoRecheck(itemKey)
		if isQualityRecheckOrigin(queueOrigin) || shouldStampQualityRecheckedAt(meta, now) {
			b.stampQualityRecheckedAt(itemKey, now)
		}
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}

	// Detect missing pages (including newly added CIDs and MultiPart: first -> all)
	// while recognizing shifted local CIDs after author removed an earlier part (DEC-102).
	dlCfg := b.GetSettings().Download
	var missingPages []int
	for _, pg := range vd.Pages {
		if dlCfg.MultiPart == "first" && pg.Page != 1 {
			continue
		}
		alreadyCached := false
		if pg.CID > 0 {
			alreadyCached = cachedCIDs[pg.CID]
		} else {
			alreadyCached = cachedPages[pg.Page]
		}
		if !alreadyCached {
			missingPages = append(missingPages, pg.Page)
		}
	}
	if library.NeedsCompletion(meta) || len(missingPages) > 0 {
		var pagesToFetch []int
		if library.NeedsCompletion(meta) {
			for _, pg := range vd.Pages {
				if dlCfg.MultiPart == "first" && pg.Page != 1 {
					continue
				}
				pagesToFetch = append(pagesToFetch, pg.Page)
			}
		} else {
			pagesToFetch = missingPages
		}
		if len(pagesToFetch) > 0 {
			detailCopy := vd
			tasks, enqErr := b.EnqueueVideoCache(probeCtx, download.VideoEnqueueRequest{
				BVID:   bvid,
				Detail: &detailCopy,
				Pages:  []int{pagesToFetch[0]},
				Source: "queue",
				ForMid: forMid,
			})
			if enqErr != nil {
				return queueEnqueued{}, enqErr
			}
			var ids []string
			for _, t := range tasks {
				ids = append(ids, t.TaskID)
			}
			var nextParts []queuePartEnqueuer
			var pendingPages []int
			for _, pNum := range pagesToFetch[1:] {
				pendingPages = append(pendingPages, pNum)
				nextParts = append(nextParts, b.makeBilibiliPartEnqueuer(bvid, &detailCopy, pNum, forMid))
			}
			return queueEnqueued{
				taskIDs:      ids,
				itemKey:      itemKey,
				title:        trimQueueSummaryTitle(firstNonEmpty(vd.Title, v.Title, bvid)),
				nextParts:    nextParts,
				pendingPages: pendingPages,
			}, nil
		}
	}

	// Refresh local metadata from latest GetItem before evaluating streams/extras.
	freshMeta, exists, gErr := b.lib.GetItem(itemKey)
	if gErr != nil || !exists {
		freshMeta = meta
	}
	if len(freshMeta.Parts) == 0 {
		stampRecheckedOnly()
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}

	// Evaluate missing extras across ALL cached parts (P1..PN, DEC-096).
	needChapters := false
	needDanmaku := false
	needSubtitles := false
	for _, lp := range freshMeta.Parts {
		if lp.CID <= 0 {
			continue
		}
		if _, onRemote := remoteCIDPage[lp.CID]; !onRemote {
			continue
		}
		if !lp.ChaptersChecked && len(lp.Chapters) == 0 && freshMeta.CacheStandardVersion < library.BilibiliVideoStandardVersion {
			needChapters = true
		}
		if dlCfg.SaveDanmaku && (strings.TrimSpace(lp.Danmaku) == "" || lp.DanmakuState != "saved") {
			needDanmaku = true
		}
		if dlCfg.SaveSubtitles && (lp.SubtitleState != "saved" || (dlCfg.IncludeAI && !lp.SubtitleIncludesAI)) {
			needSubtitles = true
		}
	}
	needCover := dlCfg.SaveCover && strings.TrimSpace(vd.Cover) != "" && (!hasMediaRole(freshMeta.Media, "cover") || bilibiliVideoCoverNeedsUpgrade(freshMeta))
	needExtras := needChapters || needDanmaku || needSubtitles || needCover

	// DEC-096 Request-saving optimization: when all cached parts' video/audio
	// streams are already at ceiling (requiring Available.ProbedAt >= PubTs + 72h
	// when PubTs > 0, #298), skip PlayURL completely (0 PlayURL calls)
	// and pass pre-fetched VideoDetail directly to CacheSupplementWithDetail!
	probedAfter72h := freshMeta.PubTs > 0 && library.BilibiliAllPartsProbedAfterPublishWindow(freshMeta)
	if bilibiliVideoStreamsAtCeiling(freshMeta, dlCfg, now) {
		freshMeta.RemotePartCount = len(vd.Pages)
		library.RecordTextHistoryOnUpdate(&freshMeta, vd.Title, vd.Desc, "queue_probe", now)
		if needExtras {
			// Persist RemotePartCount/header WITHOUT prematurely stamping CacheStandardVersion!
			if freshMeta.ItemDir != "" {
				_, _ = b.lib.SaveItemMetadataOnly(freshMeta.ItemDir, freshMeta)
			}
			detailCopy := vd
			t, sErr := b.dl.CacheSupplementWithDetail(probeCtx, freshMeta.RawID, "queue", &detailCopy)
			if sErr != nil {
				return queueEnqueued{}, sErr
			}
			b.events.PublishSite(EventTaskUpdated, string(site.Bilibili), "enqueued:supplement:"+freshMeta.RawID)
			return queueEnqueued{
				taskIDs: []string{t.TaskID},
				itemKey: itemKey,
				title:   trimQueueSummaryTitle(firstNonEmpty(vd.Title, freshMeta.Title, bvid)),
			}, nil
		}
		hasPendingSidecarDefrag := download.HasPendingBilibiliAudioSidecarDefrag(freshMeta)
		freshMeta.UpgradeCheckedAt = nowStr
		freshMeta.RecheckedAt = nowStr
		if isQualityRecheckOrigin(queueOrigin) || (probedAfter72h && shouldStampQualityRecheckedAt(freshMeta, now)) {
			freshMeta.QualityRecheckedAt = nowStr
		}
		if !hasPendingSidecarDefrag {
			freshMeta.RecheckedStandardVersion = library.BilibiliVideoStandardVersion
		}
		freshMeta.UpgradeAvailable = false
		freshMeta.UpgradeHint = ""
		if !hasPendingSidecarDefrag && bilibiliVideoCanStampStandardMeta(freshMeta) && freshMeta.CacheStandardVersion < library.BilibiliVideoStandardVersion {
			freshMeta.CacheStandardVersion = library.BilibiliVideoStandardVersion
		}
		if library.IsAutoRecheckVersionReleased(freshMeta) && freshMeta.SkipAutoRecheckVersion < library.BilibiliVideoStandardVersion {
			freshMeta.SkipAutoRecheckVersion = library.BilibiliVideoStandardVersion
		}
		if freshMeta.ItemDir != "" {
			_, _ = b.lib.SaveItemMetadataOnly(freshMeta.ItemDir, freshMeta)
		}
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}

	// Probe PlayURL across all cached parts not yet at stream ceiling (P1..PN).
	playOpts := b.bilibiliPlaySelectionOpts()
	anyBetter := false
	anyDowngraded := false
	probedAny := false
	for idx := range freshMeta.Parts {
		lp := freshMeta.Parts[idx]
		if lp.CID <= 0 {
			continue
		}
		if _, onRemote := remoteCIDPage[lp.CID]; !onRemote {
			continue
		}
		if bilibiliPartStreamAtCeilingForPubTs(freshMeta.PubTs, lp, dlCfg) {
			continue
		}
		probedAny = true
		partOpts := playOpts
		localExceedsCap := lp.Video.Quality > 0 && !bilibili.VideoAllowedByTargetQn(lp.Video.Quality, lp.Video.Width, lp.Video.Height, partOpts.TargetQn)
		if localExceedsCap {
			partOpts.TargetQn = bilibili.TargetQnForVideo(lp.Video.Quality, lp.Video.Width, lp.Video.Height)
			partOpts.PreserveVideoCeiling = &bilibili.VideoQualityCeiling{
				Quality: lp.Video.Quality,
				Width:   lp.Video.Width,
				Height:  lp.Video.Height,
			}
		}
		expectedDur := lp.Duration
		if rp, ok := remoteByCID[lp.CID]; ok && rp.Duration > 0 {
			expectedDur = rp.Duration
		} else if rp, ok := remoteByPage[lp.Page]; ok && rp.Duration > 0 {
			expectedDur = rp.Duration
		}
		partOpts.ExpectedDurationSec = expectedDur
		playPlan, pErr := b.bili.PlayURL(probeCtx, bvid, lp.CID, partOpts)
		if pErr != nil {
			isBlockedOrForbidden := bilibili.IsKind(pErr, bilibili.ErrKindForbidden) ||
				site.IsKind(pErr, site.ErrKindForbidden) ||
				site.IsKind(pErr, site.ErrKindBlocked)
			if bilibili.IsKind(pErr, bilibili.ErrKindUnavailable) ||
				site.IsKind(pErr, site.ErrKindUnavailable) ||
				isBlockedOrForbidden {
				// (c) Preview-only / restricted -> preserve V1 untouched & arm Gate C cooldown!
				stampRecheckedOnly()
				return queueEnqueued{itemKey: itemKey, probedNoTask: true, probeRejected: isBlockedOrForbidden}, nil
			}
			return queueEnqueued{}, pErr
		}
		playPlan.Available.ProbedAt = nowStr
		b.cacheBilibiliPlayPlan(bvid, lp.CID, partOpts, &playPlan)
		audioFloor := bilibili.EffectiveAudioFloor(lp.Audio.Quality, partOpts, playPlan.Available)
		videoCmp := bilibili.CompareVideoQuality(
			playPlan.Video.Quality, playPlan.Video.Width, playPlan.Video.Height,
			lp.Video.Quality, lp.Video.Width, lp.Video.Height,
		)
		videoBetter := !localExceedsCap && videoCmp > 0
		audioBetter := playPlan.Audio != nil && biliAudioPriority(playPlan.Audio.Quality) > biliAudioPriority(lp.Audio.Quality)
		videoDowngraded := videoCmp < 0
		audioDowngraded := audioFloor > 0 && (playPlan.Audio == nil || biliAudioPriority(playPlan.Audio.Quality) < biliAudioPriority(audioFloor))

		if videoDowngraded || audioDowngraded {
			anyDowngraded = true
			continue
		}
		freshMeta.Parts[idx].Available = library.PartAvailableInfo{
			AcceptQuality: playPlan.Available.AcceptQuality,
			Formats:       playPlan.Available.Formats,
			Returned:      playPlan.Available.Returned,
			BestVideo:     playPlan.Available.BestVideo,
			BestAudio:     playPlan.Available.BestAudio,
			HasDolby:      playPlan.Available.HasDolby,
			HasFlac:       playPlan.Available.HasFlac,
			ProbedAt:      nowStr,
			Downgraded:    playPlan.Available.Downgraded,
			DowngradeHint: playPlan.Available.DowngradeHint,
		}
		if videoBetter || audioBetter {
			anyBetter = true
			break
		}
	}

	if !probedAny || (anyDowngraded && !anyBetter) {
		// (c) Remote stream downgraded (e.g. lost VIP) -> preserve V1 untouched & arm Gate C cooldown!
		stampRecheckedOnly()
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}

	freshMeta.RemotePartCount = len(vd.Pages)

	// (b) Same-CID higher quality stream available -> enqueue upgrade!
	if anyBetter {
		freshMeta.UpgradeCheckedAt = nowStr
		freshMeta.RecheckedAt = nowStr
		freshMeta.UpgradeAvailable = true
		if freshMeta.ItemDir != "" {
			_, _ = b.lib.SaveItem(freshMeta.ItemDir, freshMeta)
		}
		t, uErr := b.dl.UpgradeWithSource(probeCtx, itemKey, "queue")
		if uErr != nil {
			return queueEnqueued{}, uErr
		}
		b.events.PublishSite(EventTaskUpdated, string(site.Bilibili), "enqueued:upgrade:"+itemKey)
		return queueEnqueued{
			taskIDs: []string{t.TaskID},
			itemKey: itemKey,
			title:   trimQueueSummaryTitle(firstNonEmpty(vd.Title, freshMeta.Title, bvid)),
		}, nil
	}

	// Check missing chapters / danmaku / subtitles across P1..PN WITHOUT prematurely
	// stamping CacheStandardVersion before CacheSupplement finishes (DEC-096).
	if needExtras {
		library.RecordTextHistoryOnUpdate(&freshMeta, vd.Title, vd.Desc, "queue_probe", now)
		freshMeta.UpgradeCheckedAt = nowStr
		freshMeta.RecheckedAt = nowStr
		if isQualityRecheckOrigin(queueOrigin) || shouldStampQualityRecheckedAt(freshMeta, now) {
			freshMeta.QualityRecheckedAt = nowStr
		}
		freshMeta.UpgradeAvailable = false
		freshMeta.UpgradeHint = ""
		if freshMeta.ItemDir != "" {
			_, _ = b.lib.SaveItem(freshMeta.ItemDir, freshMeta)
		}
		detailCopy := vd
		t, sErr := b.dl.CacheSupplementWithDetail(probeCtx, freshMeta.RawID, "queue", &detailCopy)
		if sErr != nil {
			return queueEnqueued{}, sErr
		}
		b.events.PublishSite(EventTaskUpdated, string(site.Bilibili), "enqueued:supplement:"+freshMeta.RawID)
		return queueEnqueued{
			taskIDs: []string{t.TaskID},
			itemKey: itemKey,
			title:   trimQueueSummaryTitle(firstNonEmpty(vd.Title, freshMeta.Title, bvid)),
		}, nil
	}

	// (a) No-op (already at current standard and streams probed): stamp RecheckedAt so subsequent sweeps skip with 0 calls!
	hasPendingSidecarDefrag := download.HasPendingBilibiliAudioSidecarDefrag(freshMeta)
	library.RecordTextHistoryOnUpdate(&freshMeta, vd.Title, vd.Desc, "queue_probe", now)
	freshMeta.UpgradeCheckedAt = nowStr
	freshMeta.RecheckedAt = nowStr
	if isQualityRecheckOrigin(queueOrigin) || shouldStampQualityRecheckedAt(freshMeta, now) {
		freshMeta.QualityRecheckedAt = nowStr
	}
	if !hasPendingSidecarDefrag {
		freshMeta.RecheckedStandardVersion = library.BilibiliVideoStandardVersion
	}
	freshMeta.UpgradeAvailable = false
	freshMeta.UpgradeHint = ""
	if !hasPendingSidecarDefrag && bilibiliVideoCanStampStandardMeta(freshMeta) && freshMeta.CacheStandardVersion < library.BilibiliVideoStandardVersion {
		freshMeta.CacheStandardVersion = library.BilibiliVideoStandardVersion
	}
	if library.IsAutoRecheckVersionReleased(freshMeta) && freshMeta.SkipAutoRecheckVersion < library.BilibiliVideoStandardVersion {
		freshMeta.SkipAutoRecheckVersion = library.BilibiliVideoStandardVersion
	}
	if freshMeta.ItemDir != "" {
		_, _ = b.lib.SaveItem(freshMeta.ItemDir, freshMeta)
	}
	return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
}

func bilibiliVideoCanStampStandardMeta(meta library.ItemMetadata) bool {
	if meta.Status != "complete" || library.NeedsCompletion(meta) || len(meta.Missing) > 0 {
		return false
	}
	for _, part := range meta.Parts {
		if part.Available.Downgraded {
			return false
		}
	}
	return true
}

func (b *Backend) cacheBilibiliPlayPlan(bvid string, cid int64, opts bilibili.PlaySelectionOptions, plan *bilibili.PlayPlan) {
	if b == nil || b.dl == nil || plan == nil || cid <= 0 || strings.TrimSpace(bvid) == "" {
		return
	}
	cp := *plan
	b.dl.CacheBilibiliPlayPlan(bvid, cid, opts, &cp)
}
