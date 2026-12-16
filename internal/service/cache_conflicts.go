package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
)

const (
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
		out = append(out, b.conflictRecordToDTO(r, authorUID, authorName, title, avatarKey))
	}
	return out, nil
}

func (b *Backend) conflictRecordToDTO(r cacheConflictRecord, authorUID, authorName, title, avatarKey string) CacheConflictDTO {
	return CacheConflictDTO{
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
		StageState:        r.StageState,
		StageDirName:      r.StageDirName,
		StagedFingerprint: r.StagedFingerprint,
		StagedAt:          r.StagedAt,
		StageDegraded:     r.StageDegraded,
		StageMissingCount: r.StageMissingCount,
		StageFileCount:    r.StageFileCount,
		StageTotalBytes:   r.StageTotalBytes,
		StageError:        r.StageError,
	}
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
	if b == nil {
		return false
	}
	if b.conflictStager != nil && b.conflictStager.HasActiveWork() {
		return true
	}
	if b.conflicts == nil {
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

	// "保留本地": zero network calls, zero CacheDir mutations to V1; cancel any
	// in-flight pre-cache, record ignored fingerprint, remove conflict, and clean stage dir.
	if normChoice == ConflictKeepLocal {
		if b.conflictStager != nil {
			b.conflictStager.CancelConflictAndWait(cleanID)
		}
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
		if b.conflictPrefetch != nil {
			b.conflictPrefetch.DeleteItemKey(rec.ItemKey)
		}
		if rec.StageDirName != "" {
			b.removeConflictStageDirForItem(rec.ItemKey, rec.StageDirName)
		}
		b.cleanupConflictDownloadTasks([]string{rec.ItemKey})
		if b.events != nil {
			b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
		}
		return nil
	}

	// "保留两版" / "用新版替换": check migration barrier atomically under s.mu
	// before transitioning state to Resolving. Re-check active background
	// staging under s.mu to seal any TOCTOU window between AwaitConflict and
	// Lock. Verified offline stages bypass site login; unverified/pending/failed
	// records require login for live fetch.
	s := b.conflicts
	var (
		rec              cacheConflictRecord
		siteID           site.ID
		verifiedManifest download.ConflictStageManifest
		hasVerifiedStage bool
		prevState        string
		prevLastErr      string
	)
	const maxStageAwaitLoops = 50
	for attempt := 0; ; attempt++ {
		if b.conflictStager != nil && b.conflictStager.IsConflictActive(cleanID) {
			if err := b.conflictStager.AwaitConflict(ctx, cleanID); err != nil {
				return err
			}
		}

		// Pre-check verified offline stage outside s.mu to avoid disk I/O under lock.
		snapRec, snapOK := s.recordByID(cleanID)
		verifiedManifest = download.ConflictStageManifest{}
		hasVerifiedStage = false
		if snapOK {
			verifiedManifest, hasVerifiedStage = b.verifyOfflineConflictStage(snapRec)
		}

		s.mu.Lock()
		if err := b.cacheMigrationBlockErr(); err != nil {
			s.mu.Unlock()
			return err
		}
		idx := -1
		rec = cacheConflictRecord{}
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
		activeNow := b.conflictStager != nil && b.conflictStager.IsConflictActive(cleanID)
		if rec.StageState == ConflictStageStateDownloading || activeNow {
			s.mu.Unlock()
			if activeNow {
				if err := b.conflictStager.AwaitConflict(ctx, cleanID); err != nil {
					return err
				}
				continue
			}
			if attempt >= maxStageAwaitLoops {
				return fmt.Errorf("%w", errConflictBusy)
			}
			t := time.NewTimer(10 * time.Millisecond)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
			continue
		}
		// If staging completed between our pre-check and s.mu.Lock, re-verify outside s.mu.
		if !hasVerifiedStage &&
			(rec.StageState == ConflictStageStateReady || rec.StageState == ConflictStageStatePartial) &&
			rec.StageDirName != "" &&
			(rec.StageDirName != snapRec.StageDirName || rec.StageState != snapRec.StageState) &&
			attempt < maxStageAwaitLoops {
			s.mu.Unlock()
			continue
		}

		var sErr error
		siteID, sErr = normalizeExplicitSiteID(rec.Site)
		if sErr != nil {
			s.mu.Unlock()
			return sErr
		}

		// Ensure pre-checked stage still matches current record under lock.
		if hasVerifiedStage && (rec.StageDirName != snapRec.StageDirName || rec.StagedFingerprint != snapRec.StagedFingerprint) {
			hasVerifiedStage = false
		}

		// Truth table: degraded partial stage refuses use_remote immediately (V1 untouched, stage preserved for keep_both).
		if hasVerifiedStage && verifiedManifest.Status == download.ConflictStageStatusPartial && verifiedManifest.Degraded && normChoice == ConflictUseRemote {
			refErr := fmt.Errorf("%w：%s", ErrRemoteDegradedRefused, firstNonEmpty(verifiedManifest.DegradedReason, rec.StageError, "新版部分媒体已失效或降级"))
			formatted := b.formatConflictFailure(normChoice, refErr)
			s.records[idx].State = ConflictStateFailed
			s.records[idx].LastError = formatted
			_ = s.saveLocked()
			s.mu.Unlock()
			if b.events != nil {
				b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
			}
			return refErr
		}

		if !hasVerifiedStage {
			if authErr := b.requireSiteLogin(siteID); authErr != nil {
				// Logged-out + already known degraded stage failure -> surface ErrRemoteDegradedRefused.
				if rec.StageState == ConflictStageStateFailed && rec.StageDegraded {
					refErr := fmt.Errorf("%w：%s", ErrRemoteDegradedRefused, firstNonEmpty(rec.StageError, "远端内容已失效、受限或降级"))
					formatted := b.formatConflictFailure(normChoice, refErr)
					s.mu.Unlock()
					return wrapConflictChoiceError(normChoice, refErr, formatted)
				}
				s.mu.Unlock()
				return authErr
			}
		}

		prevState = s.records[idx].State
		prevLastErr = s.records[idx].LastError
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
		break
	}

	if b.events != nil {
		b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
	}

	committedStageDir, execErr := b.executeConflictResolution(ctx, rec, siteID, normChoice, hasVerifiedStage)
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
		if b.conflictPrefetch != nil {
			b.conflictPrefetch.DeleteItemKey(rec.ItemKey)
		}
		// Delete persistent ".trace-conflict-stage-*" ONLY after commit AND store removal succeed!
		if committedStageDir != "" {
			b.removeConflictStageDirForItem(rec.ItemKey, committedStageDir)
		}
		if rec.StageDirName != "" && rec.StageDirName != committedStageDir {
			b.removeConflictStageDirForItem(rec.ItemKey, rec.StageDirName)
		}
		b.cleanupConflictDownloadTasks([]string{rec.ItemKey})
		if b.events != nil {
			b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
			b.events.PublishSite(EventLibraryChanged, rec.Site, rec.ItemKey)
		}
		return nil
	}

	formattedErr := b.formatConflictFailure(normChoice, execErr)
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
	return wrapConflictChoiceError(normChoice, execErr, formattedErr)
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
			if sErr == nil && b.requireSiteLogin(siteID) != nil && !b.hasOfflineCommittableStage(item, normChoice) {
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

type conflictChoiceError struct {
	cause error
	msg   string
}

func (e *conflictChoiceError) Error() string { return e.msg }
func (e *conflictChoiceError) Unwrap() error { return e.cause }

func wrapConflictChoiceError(choice string, cause error, formatted string) error {
	if cause == nil {
		return nil
	}
	if choice == ConflictKeepBoth && errors.Is(cause, ErrRemoteDegradedRefused) && strings.TrimSpace(formatted) != "" {
		return &conflictChoiceError{cause: cause, msg: formatted}
	}
	return cause
}

func (b *Backend) formatConflictFailure(choice string, err error) string {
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
	if choice == ConflictKeepBoth && errors.Is(err, ErrRemoteDegradedRefused) {
		reason := strings.TrimPrefix(msg, ErrRemoteDegradedRefused.Error())
		reason = strings.TrimLeft(strings.TrimSpace(reason), ":：- ")
		reason = strings.TrimSuffix(reason, conflictUnchangedSuffix)
		reason = strings.TrimRight(strings.TrimSpace(reason), "。.；;")
		if reason != "" {
			msg = "源站新版已失效、受限或降级，无法保存新版：" + reason
		} else {
			msg = "源站新版已失效、受限或降级，无法保存新版"
		}
	}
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

func (b *Backend) executeConflictResolution(ctx context.Context, rec cacheConflictRecord, siteID site.ID, choice string, hasVerifiedStage bool) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if b.dl == nil {
		return "", &site.Error{Kind: site.ErrKindUnavailable, Message: "下载管理器未初始化"}
	}

	// Fast offline path: commit an already-verified pre-cached V2 stage directly
	// via transient clone swap (zero network calls, works even when logged out).
	if hasVerifiedStage && strings.TrimSpace(rec.StageDirName) != "" {
		if _, err := b.dl.CommitStagedConflictSwap(ctx, rec.ItemKey, rec.StageDirName, rec.StagedFingerprint, choice); err != nil {
			return "", wrapDegradedIfRemoteInvalid(err)
		}
		return rec.StageDirName, nil
	}

	// On-demand fallback (legacy un-staged / pending / retry after failure):
	// fetch live payload -> stage into persistent ".trace-conflict-stage-*" ->
	// persist stage metadata -> commit via the exact same offline swap path.
	manualCtx := site.WithManualProbe(ctx)
	var payload conflictPrefetchedPayload
	var hasPrefetch bool
	if b.conflictPrefetch != nil {
		payload, hasPrefetch = b.conflictPrefetch.Take(rec.ItemKey, rec.RemoteFingerprint)
	}
	if !hasPrefetch {
		var prepErr error
		payload, prepErr = b.prepareConflictStagePayload(manualCtx, rec, siteID)
		if prepErr != nil {
			wrapped := wrapDegradedIfRemoteInvalid(prepErr)
			_, _, _ = b.conflicts.applyStageFailed(rec.ID, isConflictStageDegradedError(wrapped), wrapped.Error(), "", false)
			return "", wrapped
		}
	}

	stageRes, stageErr := b.dl.StageConflictSnapshot(manualCtx, download.ConflictStageRequest{
		ConflictID:        rec.ID,
		ItemKey:           rec.ItemKey,
		Site:              siteID,
		Kind:              rec.Kind,
		TargetID:          rec.TargetID,
		RemoteFingerprint: rec.RemoteFingerprint,
		Via:               rec.Via,
		Source:            "manual",
		WorkPlan:          payload.WorkPlan,
		Video:             payload.Video,
		Dynamic:           payload.Dynamic,
	})
	if stageErr != nil {
		wrapped := wrapDegradedIfRemoteInvalid(stageErr)
		_, _, _ = b.conflicts.applyStageFailed(rec.ID, isConflictStageDegradedError(wrapped), wrapped.Error(), "", false)
		return "", wrapped
	}

	prevStageDir, _, _, _ := b.conflicts.applyStageSuccess(rec.ID, rec.RemoteFingerprint, stageRes)
	if prevStageDir != "" && prevStageDir != stageRes.StageDirName {
		b.removeConflictStageDirForItem(rec.ItemKey, prevStageDir)
	}
	b.onManualSiteRequestSuccess(siteID)

	if stageRes.Status == download.ConflictStageStatusPartial && stageRes.Degraded && choice == ConflictUseRemote {
		return "", fmt.Errorf("%w：%s", ErrRemoteDegradedRefused, firstNonEmpty(stageRes.DegradedReason, "新版部分媒体已失效或降级"))
	}

	if _, err := b.dl.CommitStagedConflictSwap(ctx, rec.ItemKey, stageRes.StageDirName, stageRes.StagedFingerprint, choice); err != nil {
		return "", wrapDegradedIfRemoteInvalid(err)
	}
	return stageRes.StageDirName, nil
}
