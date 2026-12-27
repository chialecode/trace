package download

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
)

// WorkDiffVerdict is the single authoritative classification produced by
// EvaluateWorkPlan when comparing a remote WorkDownloadPlan against a locally
// cached library.ItemMetadata.
type WorkDiffVerdict string

const (
	// WorkVerdictNoOp means local cache is already up-to-date and no media
	// replacement, completion, enrichment, or metadata backfill is required.
	WorkVerdictNoOp WorkDiffVerdict = "no_op"

	// WorkVerdictTier0MetaOnly means media files are unchanged and up-to-date,
	// while non-destructive metadata-only backfill (e.g. derived/missing media
	// IDs, EditCount, structured links, or standard version stamp) is available.
	WorkVerdictTier0MetaOnly WorkDiffVerdict = "tier0_meta_only"

	// WorkVerdictSafeUpgrade means existing local slots can be safely upgraded
	// or completed (higher quality video/image, missing media/cover/music,
	// Weibo NoWM/placeholder/GIF/EditHistory backfill, X Article/LongText
	// expansion, or unprotected local cache).
	WorkVerdictSafeUpgrade WorkDiffVerdict = "safe_upgrade"

	// WorkVerdictSafeSuperset means the remote plan non-destructively adds new
	// media or thread parts while preserving all existing local media in order
	// (DEC-102 / DEC-096).
	WorkVerdictSafeSuperset WorkDiffVerdict = "safe_superset"

	// WorkVerdictSafePureDeletion means the remote plan is a strict non-empty
	// ordered subset of local media (DEC-102: author deleted some media items
	// while leaving all remaining items unchanged; local keeps deleted items).
	WorkVerdictSafePureDeletion WorkDiffVerdict = "safe_pure_deletion"

	// WorkVerdictDegraded means remote media is unavailable, empty, HLS-only
	// replacing MP4, or lower quality than the locally cached version and must
	// not overwrite V1 (Invariant #2).
	WorkVerdictDegraded WorkDiffVerdict = "degraded"

	// WorkVerdictConflict means a substantive V1-vs-V2 mismatch (media swap,
	// reorder, type flip, duration change, missing-ID guard, or text edit)
	// requires explicit user resolution via Tasks › 内容冲突.
	WorkVerdictConflict WorkDiffVerdict = "conflict"
)

// WorkEvalOptions controls evaluation context for EvaluateWorkPlan.
// The zero value uses safe defaults: respecting Weibo checked anti-loop
// ceilings, non-forced automatic/manual mode, and current UTC time.
type WorkEvalOptions struct {
	// ItemKey and RawID override local.ItemKey / local.RawID when provided.
	ItemKey string
	RawID   string

	// Origin tags any emitted ConflictNotice (e.g. "manual", "full_cache",
	// "auto_cache", "cache_queue", "download"). Defaults to "download".
	Origin string

	// ConflictResolution is the explicit resolution mode ("", "keep_both",
	// "use_remote", "keep_local").
	ConflictResolution string

	// ForceOverwrite indicates explicit manual force-redownload (DEC-079).
	ForceOverwrite bool

	// DownloadSettings supplies cover/download flags used when evaluating
	// whether a plan has safe work to do.
	DownloadSettings settings.DownloadSettings

	// IgnoreCheckedCeilings disables Weibo anti-loop checked ceilings when true
	// (e.g. explicit manual recheck). Default false respects active ceilings.
	IgnoreCheckedCeilings bool

	// TrustManifestMedia trusts manifest-recorded media paths without re-hashing
	// files on disk (for zero-API metadata-only list inspection in service).
	// Lightweight header probes (image dimensions, MP4 moov atoms, Weibo
	// placeholder GIF checks) still run when local.ItemDir is non-empty.
	TrustManifestMedia bool

	// DisableWeiboNoWM suppresses Weibo watermark-free companion upgrade
	// triggers (e.g. when WeiboRemoveWatermark is disabled or the item's NoWM
	// state was already evaluated).
	DisableWeiboNoWM bool

	// RemoteTextTruncated marks plan.Desc as an abbreviated list-API snippet
	// (e.g. Weibo IsLongText && !LongTextFetched) so text mismatches do not
	// raise false text-edit conflicts.
	RemoteTextTruncated bool

	// RemoteIsLongText indicates a Weibo long-text post where truncated-prefix
	// expansion remains exempt even when remote EditCount > 0 and local EditCount == 0.
	RemoteIsLongText bool

	// RemoteHasNewerEditRevision signals that the remote payload explicitly
	// exposes a newer edit revision ID (e.g. X EditTweetIDs with a latest ID
	// different from post.ID / local.RawID, including synthetic non-snowflake IDs).
	RemoteHasNewerEditRevision bool

	// Now is the evaluation clock for retry/ceiling checks. Defaults to
	// time.Now().UTC() when zero.
	Now time.Time
}

// VideoStreamMetrics captures normalized stream parameters for one side
// (local or remote), shared by pure evaluation and pure formatting.
type VideoStreamMetrics struct {
	Width        int
	Height       int
	FPS          int
	Bitrate      int64
	Bytes        int64 // local file size or remote ExpectedSize
	DurationSec  int
	QualityName  string
	Gear         string
	Codec        string
	DynamicRange string
	HLSOnly      bool
	HasOriginal  bool
	Tier         int // normalized resolution tier (e.g. 2160, 1080, 720)
}

// DowngradeDetail captures one structured slot/stream quality or transport
// downgrade produced by EvaluateWorkPlan. degraded_quality_detail.go formats
// this purely into user-facing summary and field-by-field diff lines.
type DowngradeDetail struct {
	Site            site.ID
	Slot            string // e.g. "视频", "第 2 页实况视频", "第 1 项视频"
	SlotIndex       int    // 0 for single video; 1-based page index for NotePages
	IsMotion        bool
	IsGIF           bool
	Dimension       string // e.g. "分辨率", "分辨率档位", "原画档位", "动态范围", "帧率", "码率", "传输格式"
	HLSOnly         bool
	ReusedUntouched bool // true when Douyin multi-page original slot is copied untouched during safe upgrade
	Local           VideoStreamMetrics
	Remote          VideoStreamMetrics
}

// SlotAction describes the evaluated outcome for one remote media slot.
type SlotAction string

const (
	SlotActionNoOp     SlotAction = "no_op"
	SlotActionAdd      SlotAction = "add"
	SlotActionUpgrade  SlotAction = "upgrade"
	SlotActionDegraded SlotAction = "degraded"
	SlotActionConflict SlotAction = "conflict"
)

// SlotDiff captures the per-slot evaluation result for either a single video
// (IsSingleVideo == true, SlotIndex == 0) or a 1-based PlannedNotePage slot.
type SlotDiff struct {
	SlotIndex       int // 0 for single video; 1-based remote page index for NotePages
	IsSingleVideo   bool
	MatchedLocalIdx int // -1 when unmatched (newly added) or single-video item
	Action          SlotAction
	UpgradeTrigger  string           // non-empty when Action == SlotActionUpgrade or SlotActionAdd
	Downgrade       *DowngradeDetail // non-nil when this slot has a quality/transport downgrade
	ConflictReason  string           // non-empty when this slot triggered a conflict
}

// WorkDiffReport is the complete, pure evaluation result returned by EvaluateWorkPlan.
type WorkDiffReport struct {
	Verdict WorkDiffVerdict

	// DerivedLocalMediaIDs reports whether offline media-ID derivation populated
	// previously missing media IDs on local during evaluation.
	DerivedLocalMediaIDs bool

	// ProtectedLocal reports whether local had protected content (valid media
	// or completed item.json) that must not be silently overwritten.
	ProtectedLocal bool

	// Structural relation flags.
	IsSuperset          bool
	IsPureDeletion      bool
	IsXArticleUpgrade   bool
	IsXThreadAppend     bool
	PureDeletionMatches []int // local.NotePages indices matched by remote items when IsPureDeletion is true

	// Per-slot structured diffs (single video or each PlannedNotePage).
	Slots []SlotDiff

	// SafeWorkReasons lists non-empty item/slot triggers indicating safe media
	// upgrade, completion, or enrichment work is available.
	SafeWorkReasons []string

	// Tier0Reasons lists non-empty metadata-only backfill triggers.
	Tier0Reasons []string

	// DegradedHardMessage is set for non-slot hard degradations (e.g. remote
	// has zero usable media URLs while local has valid media).
	DegradedHardMessage string

	// Downgrades collects every slot DowngradeDetail detected against local.
	Downgrades []DowngradeDetail

	// DowngradesReusedUntouched is true when every entry in Downgrades was
	// bypassed as safe multi-page reuse (Douyin original slot copied untouched
	// while other slots have safe upgrade work to do).
	DowngradesReusedUntouched bool

	// Conflict is non-nil when Verdict == WorkVerdictConflict.
	Conflict *ConflictNotice

	// RemoteFingerprint is the canonical 64-char hex WorkConflictFingerprint
	// computed from plan so callers can match ignoredRevisions without recomputing.
	RemoteFingerprint string
}

// HasSafeWork reports whether safe non-destructive media/content upgrade,
// completion, or enrichment work is available.
func (r WorkDiffReport) HasSafeWork() bool {
	return len(r.SafeWorkReasons) > 0
}

// IsConflict reports whether the authoritative verdict is WorkVerdictConflict.
func (r WorkDiffReport) IsConflict() bool {
	return r.Verdict == WorkVerdictConflict && r.Conflict != nil
}

// IsDegraded reports whether the authoritative verdict is WorkVerdictDegraded.
func (r WorkDiffReport) IsDegraded() bool {
	return r.Verdict == WorkVerdictDegraded
}

// DegradedError formats a blocking degraded verdict into an
// ErrRemoteDegradedRefused-wrapped error, or returns nil when not degraded.
func (r WorkDiffReport) DegradedError() error {
	return FormatWorkDiffDegradedError(r)
}

// EvaluateWorkPlan is the single pure evaluator comparing a remote
// WorkDownloadPlan against a locally cached library.ItemMetadata.
// It always applies offline derived local media IDs consistently before any
// matching, downgrade, upgrade, or conflict decision.
func EvaluateWorkPlan(local library.ItemMetadata, plan WorkDownloadPlan, opts WorkEvalOptions) WorkDiffReport {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	respectChecked := !opts.IgnoreCheckedCeilings
	mode := normalizeConflictResolution(opts.ConflictResolution)
	origin := firstNonEmptyStr(strings.TrimSpace(opts.Origin), "download")
	rawID := firstNonEmptyStr(strings.TrimSpace(opts.RawID), strings.TrimSpace(plan.TargetID), strings.TrimSpace(local.RawID))
	itemKey := firstNonEmptyStr(strings.TrimSpace(opts.ItemKey), strings.TrimSpace(plan.ItemKey), strings.TrimSpace(local.ItemKey))
	if itemKey == "" && plan.Site != "" && rawID != "" {
		itemKey = library.CanonicalItemKey(string(plan.Site), firstNonEmptyStr(plan.Kind, local.Kind, "dynamic"), rawID)
	}

	local, derivedChanged := withDerivedLocalMediaIDsChanged(local)
	planAssets := buildPlanAssetIDs(plan)
	fpKind, fpAssets, fpPages, fpVidDur := extractPlanFocalShapeForFingerprint(plan, rawID, planAssets)
	fp := WorkConflictFingerprint(
		string(plan.Site),
		fpKind,
		rawID,
		fpAssets,
		plan.EditCount,
		fpPages,
		fpVidDur,
		extractPlanFocalText(plan, rawID),
	)

	trustManifest := opts.TrustManifestMedia
	report := WorkDiffReport{
		DerivedLocalMediaIDs: derivedChanged,
		ProtectedLocal:       evalLocalHasProtectedContent(local, trustManifest),
		RemoteFingerprint:    fp,
	}

	safeWorkSeen := make(map[string]bool)
	addSafeWork := func(reason string) {
		if reason != "" && !safeWorkSeen[reason] {
			safeWorkSeen[reason] = true
			report.SafeWorkReasons = append(report.SafeWorkReasons, reason)
		}
	}
	multiPageSafeWork := false
	addMultiPageSafeWork := func(reason string) {
		multiPageSafeWork = true
		addSafeWork(reason)
	}

	if !report.ProtectedLocal {
		if trustManifest && len(local.Missing) > 0 && !localNeedsRecoverableCompletion(local, plan) && len(plan.Pages) <= len(local.NotePages) {
			if plan.Site == site.Weibo && weiboHasAnyLocalPlaceholderGIF(local) {
				addSafeWork("weibo_placeholder")
				report.Verdict = WorkVerdictSafeUpgrade
				return report
			}
			report.Verdict = WorkVerdictNoOp
			return report
		}
		addSafeWork("unprotected_local")
		report.Verdict = WorkVerdictSafeUpgrade
		return report
	}

	// Single-video X/Weibo HLS-only degradation check runs before empty-media check
	// because HLS-only plans set HLSOnly=true with VideoURLs=nil.
	// Protect local progressive MP4 from downgrading to HLS, while allowing an
	// already HLS-cached item (Gear == "hls") to remain a clean no-op.
	if len(plan.Pages) == 0 &&
		((plan.Site == site.X && isXPlanHLSOnly(plan)) || (plan.Site == site.Weibo && isWeiboPlanHLSOnly(plan))) &&
		evalMediaIsValidOrLocallyModified(local, "video.mp4", trustManifest) &&
		!isLocalVideoCachedFromHLS(local.DouyinVideo) {
		detail := buildSingleHLSOnlyDowngrade(plan.Site, local, plan)
		dCopy := detail
		report.Verdict = WorkVerdictDegraded
		report.Downgrades = []DowngradeDetail{detail}
		report.Slots = []SlotDiff{{
			SlotIndex:       0,
			IsSingleVideo:   true,
			MatchedLocalIdx: -1,
			Action:          SlotActionDegraded,
			Downgrade:       &dCopy,
		}}
		return report
	}

	// Hard Invariant #2: never overwrite valid local media with empty remote media.
	if evalLocalHasValidMedia(local, trustManifest) && !planHasAnyMediaForEval(plan, trustManifest) {
		report.Verdict = WorkVerdictDegraded
		report.DegradedHardMessage = "源站当前无可用媒体，已拒绝覆盖本地缓存"
		return report
	}

	planIsSingleAudio := len(plan.Pages) == 0 && plan.AudioOnly && len(plan.AudioURLs) > 0
	localIsSingleAudio := len(local.NotePages) == 0 && local.DouyinVideo == nil &&
		((local.Music != nil && strings.TrimSpace(local.Music.File) != "") || evalMediaIsValid(local, "audio.m4a", trustManifest))

	// Single-video quality drop check.
	if len(plan.Pages) == 0 && len(local.NotePages) == 0 && !planIsSingleAudio && !localIsSingleAudio {
		if detail, downgraded := evaluateSingleVideoDowngradeDerived(local, plan, trustManifest); downgraded {
			dCopy := detail
			report.Verdict = WorkVerdictDegraded
			report.Downgrades = []DowngradeDetail{detail}
			report.Slots = []SlotDiff{{
				SlotIndex:       0,
				IsSingleVideo:   true,
				MatchedLocalIdx: -1,
				Action:          SlotActionDegraded,
				Downgrade:       &dCopy,
			}}
			return report
		}
	}

	// Unified single-pass evaluation over multi-page plan slots.
	var hlsDowngrades []DowngradeDetail
	var pageDowngrades []DowngradeDetail
	douyinLivePhotoDegraded := false
	if len(plan.Pages) > 0 {
		if localNeedsRecoverableCompletion(local, plan) {
			addMultiPageSafeWork("incomplete_or_missing")
		}
		if len(plan.Pages) > len(local.NotePages) {
			addMultiPageSafeWork("added_pages")
		}
		if isSafeXArticleUpgrade(local, plan) {
			addMultiPageSafeWork("x_article_upgrade")
		}
		if plan.Site == site.Douyin && plan.Music != nil && len(plan.Music.PlayURLs) > 0 &&
			(local.Music == nil || strings.TrimSpace(local.Music.File) == "" || !evalMediaIsValid(local, local.Music.File, trustManifest)) {
			addMultiPageSafeWork("douyin_missing_music")
		}
		if plan.Site == site.Douyin && opts.DownloadSettings.SaveCover && len(plan.CoverURLs) > 0 {
			if trigger := evaluateCoverSafeWork(local, plan, opts, respectChecked, trustManifest, now); trigger != "" {
				addMultiPageSafeWork(trigger)
			}
		}

		report.Slots = make([]SlotDiff, 0, len(plan.Pages))
		for i, p := range plan.Pages {
			pageIdx := p.Index
			if pageIdx <= 0 {
				pageIdx = i + 1
			}
			lp, matchedIdx, matched := findReusableLocalPageWithIndexDerived(local, plan, p, pageIdx, false, trustManifest)
			sd := SlotDiff{
				SlotIndex:       pageIdx,
				MatchedLocalIdx: matchedIdx,
				Action:          SlotActionNoOp,
			}
			if !matched {
				sd.MatchedLocalIdx = -1
				sd.Action = SlotActionAdd
				sd.UpgradeTrigger = "unmatched_page"
				addMultiPageSafeWork("unmatched_page")
				report.Slots = append(report.Slots, sd)
				continue
			}

			hasLocalVid := lp.Video != "" && evalMediaIsValidOrLocallyModified(local, lp.Video, trustManifest)
			hasLocalMotion := lp.Motion != "" && evalMediaIsValidOrLocallyModified(local, lp.Motion, trustManifest)
			isGIF := lp.GIF || strings.EqualFold(p.Kind, "gif") || strings.EqualFold(p.Kind, "animated_gif")
			isMotion := hasLocalMotion && !hasLocalVid

			if hasLocalVid &&
				((plan.Site == site.X && (p.HLSOnly || isXPageHLSOnly(p))) ||
					(plan.Site == site.Weibo && (p.HLSOnly || isWeiboPageHLSOnly(p)))) &&
				!isLocalVideoCachedFromHLS(lp.VideoInfo) {
				detail := buildPageHLSOnlyDowngrade(plan.Site, local, lp, p, pageIdx, isGIF)
				dCopy := detail
				hlsDowngrades = append(hlsDowngrades, detail)
				sd.Action = SlotActionDegraded
				sd.Downgrade = &dCopy
				report.Slots = append(report.Slots, sd)
				continue
			}

			if plan.Site == site.Douyin && hasLocalMotion && normalizeComparablePageKind(site.Douyin, p.Kind, false) == "image" {
				lID := ""
				if matchedIdx >= 0 {
					lID = library.NotePageMediaID(local, matchedIdx)
				} else {
					lID = library.SanitizeMediaToken(lp.MediaID)
				}
				pID := library.SanitizeMediaToken(p.MediaID)
				if lID == "" || !library.MediaIDsConflict(string(site.Douyin), lID, pID, planPageRemoteURLs(p)...) {
					douyinLivePhotoDegraded = true
					sd.Action = SlotActionDegraded
					report.Slots = append(report.Slots, sd)
					continue
				}
			}

			if (hasLocalVid || hasLocalMotion) && lp.VideoInfo != nil && !durationChangedSubstantively(lp.Duration, p.DurationSec) &&
				!(trustManifest && plan.Site == site.Douyin && len(p.OriginalURLs) > 0) {
				if detail, downgraded := evaluateVideoPageDowngrade(local, lp, plan.Site, p, pageIdx, isMotion, isGIF); downgraded {
					detail.ReusedUntouched = pageVideoSlotReusedUntouchedOnSafeUpgrade(local, lp, plan.Site, p, trustManifest, now)
					dCopy := detail
					pageDowngrades = append(pageDowngrades, detail)
					sd.Action = SlotActionDegraded
					sd.Downgrade = &dCopy
				}
			}

			if trigger := evaluateMatchedPageSafeWork(local, lp, plan.Site, p, pageIdx, opts, respectChecked, trustManifest, now); trigger != "" {
				addMultiPageSafeWork(trigger)
				if sd.Action != SlotActionDegraded {
					sd.Action = SlotActionUpgrade
					sd.UpgradeTrigger = trigger
				}
			}
			report.Slots = append(report.Slots, sd)
		}

		if len(hlsDowngrades) > 0 {
			report.Verdict = WorkVerdictDegraded
			report.Downgrades = hlsDowngrades
			return report
		}
	}

	// Structural relation & V1-vs-V2 conflict evaluation.
	planIsSingleVideo := len(plan.Pages) == 0 && !planIsSingleAudio && (len(plan.VideoURLs) > 0 || len(plan.OriginalURLs) > 0 || len(plan.HLSURLs) > 0)
	localHasRealVideo := local.DouyinVideo != nil && strings.TrimSpace(local.DouyinVideo.File) != ""
	if !localHasRealVideo {
		for _, mf := range local.Media {
			if mf.Role == "video" && strings.TrimSpace(mf.Path) != "" {
				localHasRealVideo = true
				break
			}
		}
	}
	localIsSingleVideo := len(local.NotePages) == 0 && !localIsSingleAudio &&
		(localHasRealVideo ||
			(!planIsSingleAudio && local.Kind == "video") ||
			(!planIsSingleAudio && (plan.Site == site.X || plan.Site == site.Weibo) && hasMissingItemName(local.Missing, "video.mp4")))
	isXArticleUpgrade := isSafeXArticleUpgrade(local, plan)
	isXThreadAppend := isSafeXThreadAppendDerived(local, plan)
	isSupersetEnrichment := isSafeSupersetMediaEnrichmentDerived(local, plan, trustManifest)
	pureDelMatches, isPureMediaDeletion := matchWorkPlanPureDeletionDerived(local, plan)

	report.IsXArticleUpgrade = isXArticleUpgrade
	report.IsXThreadAppend = isXThreadAppend
	report.IsSuperset = isSupersetEnrichment || isXThreadAppend
	report.IsPureDeletion = isPureMediaDeletion
	if isPureMediaDeletion && len(pureDelMatches) > 0 {
		report.PureDeletionMatches = append([]int(nil), pureDelMatches...)
	}

	reasonKind := ""
	diffDesc := ""
	conflictSlotPos := -1

	if local.Kind != "" && plan.Kind != "" && local.Kind != plan.Kind {
		reasonKind = ConflictReasonMedia
		diffDesc = fmt.Sprintf("作品类型变更（%s -> %s）", local.Kind, plan.Kind)
	} else if !isXArticleUpgrade && localIsSingleVideo != planIsSingleVideo && (evalLocalHasValidMedia(local, trustManifest) || planHasAnyMediaForEval(plan, trustManifest)) && !isXThreadAppend && !isSupersetEnrichment && !isPureMediaDeletion {
		reasonKind = ConflictReasonMedia
		diffDesc = "媒体形态变更（视频与图文互换）"
	} else if planIsSingleAudio {
		lAudioID := ""
		if len(local.AssetIDs) > 0 {
			lAudioID = library.SanitizeMediaToken(local.AssetIDs[0])
		}
		pAudioID := library.SanitizeMediaToken(plan.MediaID)
		if pAudioID == "" && len(planAssets) > 0 {
			pAudioID = planAssets[0]
		}
		if lAudioID != "" && library.MediaIDsConflict(string(plan.Site), lAudioID, pAudioID) {
			reasonKind = ConflictReasonMedia
			diffDesc = "音频源文件已替换"
		} else if durationChangedSubstantively(local.Duration, plan.DurationSec) &&
			!localMediaDurationCorroboratesPlan(local, "audio.m4a", local.Duration, plan.DurationSec, plan.ExpectedSize, plan.Bitrate) {
			reasonKind = ConflictReasonMedia
			diffDesc = fmt.Sprintf("音频时长变更（%ds -> %ds）", local.Duration, plan.DurationSec)
		}
	} else if planIsSingleVideo {
		if !isPureMediaDeletion && !isSupersetEnrichment {
			lMediaID := library.SingleVideoMediaID(local)
			pMediaID := library.SanitizeMediaToken(plan.MediaID)
			if pMediaID == "" && len(planAssets) > 0 {
				pMediaID = planAssets[0]
			}
			remURLs := planSingleVideoRemoteURLs(plan)
			if lMediaID != "" && library.MediaIDsConflict(string(plan.Site), lMediaID, pMediaID, remURLs...) {
				reasonKind = ConflictReasonMedia
				diffDesc = "视频源文件已替换"
			} else if durationChangedSubstantively(local.Duration, plan.DurationSec) &&
				!localMediaDurationCorroboratesPlan(local, "video.mp4", local.Duration, plan.DurationSec, plan.ExpectedSize, plan.Bitrate) {
				reasonKind = ConflictReasonMedia
				diffDesc = fmt.Sprintf("视频时长变更（%ds -> %ds）", local.Duration, plan.DurationSec)
			} else if lMediaID == "" && library.IsMediaIDProtectedSite(string(plan.Site)) && evalMediaIsValidOrLocallyModified(local, "video.mp4", trustManifest) {
				// Missing local media ID guard (#295): never silently replace an existing
				// valid video whose identity cannot be verified; treat upgrade, dimension
				// mismatch, or new edit revision as a conflict so local V1 stays protected.
				coverUpgradesUnverified := opts.DownloadSettings.SaveCover && len(plan.CoverURLs) > 0 &&
					evaluateCoverSafeWork(local, plan, opts, respectChecked, trustManifest, now) == "cover_upgrade"
				if localSingleVideoWouldBeReplacedByPlanAt(local, plan, respectChecked, trustManifest, now) ||
					coverUpgradesUnverified ||
					localSingleVideoDimsDifferFromPlan(local, plan, trustManifest) ||
					(plan.EditCount > 0 && local.EditCount == 0) {
					reasonKind = ConflictReasonMedia
					diffDesc = "旧清单缺少媒体标识，无法确认视频是否同源，已保护本地原文件"
				}
			}
		}
	} else if !isXArticleUpgrade && (len(local.NotePages) > 0 || len(plan.Pages) > 0) {
		if len(local.NotePages) != len(plan.Pages) {
			// DEC-102: Pure media addition (Local ⊂ Remote) or pure deletion
			// (Remote ⊂ Local, non-empty) with unchanged identities is not a conflict.
			if !isXThreadAppend && !isSupersetEnrichment && !isPureMediaDeletion {
				reasonKind = ConflictReasonMedia
				diffDesc = fmt.Sprintf("媒体数量变更（%d 项 -> %d 项）", len(local.NotePages), len(plan.Pages))
			}
		} else {
			if len(local.AssetIDs) > 0 && len(planAssets) > 0 && !planAssetsMatchLocalAssets(plan.Site, local, plan, planAssets) {
				reasonKind = ConflictReasonMedia
				diffDesc = "媒体条目列表已替换或重排"
				for i := 0; i < len(plan.Pages) && i < len(report.Slots); i++ {
					lID := library.NotePageMediaID(local, i)
					pID := library.SanitizeMediaToken(plan.Pages[i].MediaID)
					remURLs := planPageRemoteURLs(plan.Pages[i])
					if lID != "" && library.MediaIDsConflict(string(plan.Site), lID, pID, remURLs...) {
						report.Slots[i].Action = SlotActionConflict
						report.Slots[i].ConflictReason = fmt.Sprintf("第 %d 项媒体已替换", i+1)
					}
				}
			}
			for i := 0; reasonKind == "" && i < len(plan.Pages); i++ {
				lp := local.NotePages[i]
				pp := plan.Pages[i]
				lID := library.NotePageMediaID(local, i)
				pID := library.SanitizeMediaToken(pp.MediaID)
				remURLs := planPageRemoteURLs(pp)
				if lID != "" && library.MediaIDsConflict(string(plan.Site), lID, pID, remURLs...) {
					reasonKind = ConflictReasonMedia
					diffDesc = fmt.Sprintf("第 %d 项媒体已替换", i+1)
					conflictSlotPos = i
					break
				}
				lKind := normalizeComparablePageKind(plan.Site, lp.Kind, lp.GIF)
				pKind := normalizeComparablePageKind(plan.Site, pp.Kind, strings.EqualFold(pp.Kind, "gif") || strings.EqualFold(pp.Kind, "animated_gif"))
				// Upgrading a still image to a LivePhoto motion pair on the same MediaID is safe enrichment;
				// Douyin LivePhoto losing its motion clip is a remote degradation (handled above), not a conflict.
				isLivePhotoTransition := (lKind == "image" && pKind == "motion") || (plan.Site == site.Douyin && lKind == "motion" && pKind == "image")
				if lKind != pKind && !(isLivePhotoTransition && (lID == "" || pID == "" || library.MediaIDsMatch(string(plan.Site), lID, pID, remURLs...))) && lKind != "unknown" && pKind != "unknown" {
					reasonKind = ConflictReasonMedia
					diffDesc = fmt.Sprintf("第 %d 项媒体类型变更", i+1)
					conflictSlotPos = i
					break
				}
				if (lID == "" || pID == "") && lKind == "video" && durationChangedSubstantively(lp.Duration, pp.DurationSec) &&
					!localMediaDurationCorroboratesPlan(local, lp.Video, lp.Duration, pp.DurationSec, pp.ExpectedSize, pp.Bitrate) {
					reasonKind = ConflictReasonMedia
					diffDesc = fmt.Sprintf("第 %d 项视频时长变更", i+1)
					conflictSlotPos = i
					break
				}
				if lID == "" && library.IsMediaIDProtectedSite(string(plan.Site)) && localPageHasValidNonPlaceholderMedia(local, lp, plan.Site, pp, trustManifest) {
					// Missing local media ID guard (#295): never silently replace an existing
					// valid local media slot whose identity cannot be verified.
					pageIdx := pp.Index
					if pageIdx <= 0 {
						pageIdx = i + 1
					}
					if evaluateNotePageSlotUpgrade(local, lp, plan.Site, pp, pageIdx, true, false, opts.DownloadSettings.SaveCover, respectChecked, trustManifest, now) != "" ||
						localPageDimsDifferFromPlan(local, lp, plan.Site, pp, trustManifest) ||
						(plan.EditCount > 0 && local.EditCount == 0) {
						reasonKind = ConflictReasonMedia
						diffDesc = fmt.Sprintf("第 %d 项旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1)
						conflictSlotPos = i
						break
					}
				}
			}
			if reasonKind == "" && plan.Site == site.Douyin && opts.DownloadSettings.SaveCover && len(plan.CoverURLs) > 0 &&
				library.ItemHasMissingMediaIDs(local) && evaluateCoverSafeWork(local, plan, opts, respectChecked, trustManifest, now) == "cover_upgrade" {
				reasonKind = ConflictReasonMedia
				diffDesc = "旧清单缺少媒体标识，无法确认是否同源，已保护本地原文件"
			}
		}
	}

	if reasonKind == "" && plan.Site == site.Douyin && local.Music != nil && plan.Music != nil {
		if local.Music.ID != "" && plan.Music.ID != "" && local.Music.ID != plan.Music.ID {
			reasonKind = ConflictReasonMedia
			diffDesc = "图集配乐已更换"
		}
	}

	// Check X Thread edits/deletions vs pure append or ThreadAncestors prepend (DEC-096).
	if reasonKind == "" && plan.Site == site.X && len(local.Thread) > 0 && len(plan.Thread) > 0 {
		if len(plan.Thread) < len(local.Thread) {
			reasonKind = ConflictReasonText
			diffDesc = "作者自回复串帖已删减"
		} else if _, textErr, ok := findXThreadSubsequenceStart(local.Thread, plan.Thread); !ok {
			reasonKind = ConflictReasonText
			if textErr {
				diffDesc = "作者自回复串帖正文已编辑"
			} else {
				diffDesc = "作者自回复串帖结构已变更"
			}
		}
	}

	// Substantive text edit check (respecting Weibo LongText expansion, X Article upgrade & monotonic truncation guard).
	// Basic site.DownloadPlan callers leave Desc empty and only supply a display Title; compare body text
	// only when plan.Desc is present, remote edit metadata advanced, or caller requested full manifest evaluation.
	entityTextRepair := false
	longTextExpansion := false
	if reasonKind == "" && !isXArticleUpgrade {
		localRootRaw := extractLocalRootText(local)
		localTxt := normalizeCompareText(localRootRaw)
		remoteTxt := normalizeCompareText(extractPlanFocalText(plan, rawID))
		if plan.Site == site.Weibo && !opts.RemoteTextTruncated && plan.EditCount == local.EditCount && (plan.EditTs == 0 || local.EditTs == 0 || plan.EditTs == local.EditTs) {
			corrected := library.RepairEntityText(localTxt, remoteTxt)
			entityTextRepair = corrected != localTxt
			localTxt = corrected
		}
		editCountIncreased := plan.EditCount > 0 && plan.EditCount > local.EditCount
		editAdvanced := editCountIncreased || (plan.EditTs > 0 && local.EditTs > 0 && plan.EditTs > local.EditTs)
		if plan.Site == site.Weibo && local.EditCount > 0 && plan.EditCount > local.EditCount &&
			!(!opts.RemoteTextTruncated && localTxt == remoteTxt && (isSupersetEnrichment || isPureMediaDeletion)) {
			reasonKind = ConflictReasonText
			diffDesc = fmt.Sprintf("源站微博已重新编辑（第 %d 次编辑）", plan.EditCount)
		} else if plan.Site == site.X &&
			((local.EditCount == 0 && plan.EditCount > 0 && (plan.EditTs > 0 || opts.RemoteHasNewerEditRevision)) || (local.EditCount > 0 && plan.EditCount > local.EditCount)) {
			if localTxt != remoteTxt {
				reasonKind = ConflictReasonText
				diffDesc = fmt.Sprintf("源站帖子已产生新编辑版本（共 %d 次编辑）", plan.EditCount)
			} else {
				reasonKind = ConflictReasonMedia
				diffDesc = fmt.Sprintf("源站帖子已产生新编辑版本（共 %d 次编辑）", plan.EditCount)
			}
		} else if opts.RemoteTextTruncated {
			if plan.Site == site.Weibo && weiboLocalTextHasTruncationMarker(localRootRaw) {
				longTextExpansion = true
			}
		} else if strings.TrimSpace(plan.Desc) != "" || editAdvanced || trustManifest {
			allowPrefixExpansion := !editAdvanced || (plan.Site == site.Weibo && opts.RemoteIsLongText)
			bothOrTrust := (localTxt != "" && remoteTxt != "") || (trustManifest && (localTxt != "" || remoteTxt != ""))
			if bothOrTrust && localTxt != remoteTxt {
				isPrefixExpand := allowPrefixExpansion && (looksLikeTruncatedPrefix(localTxt, remoteTxt) ||
					(plan.Site == site.Weibo && weiboTextExpandsTruncatedLocal(localRootRaw, extractPlanFocalText(plan, rawID))))
				isRemotePrefix := allowPrefixExpansion && looksLikeTruncatedPrefix(remoteTxt, localTxt)
				if !isPrefixExpand && !isRemotePrefix {
					reasonKind = ConflictReasonText
					diffDesc = "正文内容已编辑"
				} else if isPrefixExpand {
					longTextExpansion = true
				}
			} else if editAdvanced && localTxt != remoteTxt {
				reasonKind = ConflictReasonText
				diffDesc = "源站记录了新的编辑版本"
			}
		}
	}

	// Annotate conflicted slot in report.Slots when applicable.
	if reasonKind != "" && conflictSlotPos >= 0 && conflictSlotPos < len(report.Slots) {
		report.Slots[conflictSlotPos].Action = SlotActionConflict
		report.Slots[conflictSlotPos].ConflictReason = diffDesc
	}

	// Resolve multi-page downgrades with exact safeMultiPageReuse semantics:
	// blocking downgrades always take precedence over Conflict (Invariant #2).
	if douyinLivePhotoDegraded && reasonKind == "" {
		report.Verdict = WorkVerdictDegraded
		report.DegradedHardMessage = "源站实况图已退化为静态图，已拒绝覆盖本地缓存"
		return report
	}
	if len(pageDowngrades) > 0 {
		report.Downgrades = pageDowngrades
		safeMultiPageReuse := mode == "" && !opts.ForceOverwrite && reasonKind == "" &&
			allDowngradesReusedUntouched(pageDowngrades) &&
			multiPageSafeWork
		if !safeMultiPageReuse {
			report.Verdict = WorkVerdictDegraded
			return report
		}
		report.DowngradesReusedUntouched = true
	}

	// Record single-video SlotDiff when plan is a single video (including conflict/pure-deletion/upgrade/no-op).
	if planIsSingleVideo {
		sd := SlotDiff{
			SlotIndex:       0,
			IsSingleVideo:   true,
			MatchedLocalIdx: -1,
			Action:          SlotActionNoOp,
		}
		if isPureMediaDeletion && len(pureDelMatches) == 1 {
			sd.MatchedLocalIdx = pureDelMatches[0]
		}
		if reasonKind != "" {
			sd.Action = SlotActionConflict
			sd.ConflictReason = diffDesc
		} else if isPureMediaDeletion && len(pureDelMatches) == 1 {
			lp := local.NotePages[pureDelMatches[0]]
			promoted := promoteSingleVideoPlanToSinglePage(plan)
			pageIdx := lp.Index
			if pageIdx <= 0 {
				pageIdx = pureDelMatches[0] + 1
			}
			if lp.VideoInfo != nil && lp.Video != "" && evalMediaIsValidOrLocallyModified(local, lp.Video, trustManifest) &&
				!durationChangedSubstantively(lp.Duration, promoted.Pages[0].DurationSec) {
				if detail, downgraded := evaluateVideoPageDowngrade(local, lp, plan.Site, promoted.Pages[0], pageIdx, false, false); downgraded {
					dCopy := detail
					report.Verdict = WorkVerdictDegraded
					report.Downgrades = []DowngradeDetail{detail}
					sd.Action = SlotActionDegraded
					sd.Downgrade = &dCopy
					report.Slots = []SlotDiff{sd}
					return report
				}
			}
			if trig := evaluateNotePageSlotUpgrade(local, lp, plan.Site, promoted.Pages[0], pageIdx, false, true, opts.DownloadSettings.SaveCover, respectChecked, trustManifest, now); trig != "" {
				sd.Action = SlotActionUpgrade
				sd.UpgradeTrigger = trig
				addSafeWork(trig)
			}
		} else {
			if !evalMediaIsValid(local, "video.mp4", trustManifest) || local.DouyinVideo == nil {
				sd.Action = SlotActionUpgrade
				sd.UpgradeTrigger = "missing_video"
				addSafeWork("missing_video")
			} else if planUpgradesSingleVideoEval(local, plan, respectChecked, trustManifest, now) ||
				(plan.Site == site.X && xSingleVideoNeedsUpgradeEval(local, plan, respectChecked, trustManifest, now)) {
				sd.Action = SlotActionUpgrade
				sd.UpgradeTrigger = "video_quality"
				addSafeWork("video_quality")
			}
		}
		report.Slots = []SlotDiff{sd}
	}

	if reasonKind != "" {
		notice := sanitizeConflictNotice(ConflictNotice{
			ItemKey:           itemKey,
			Site:              string(plan.Site),
			Kind:              plan.Kind,
			TargetID:          rawID,
			AuthorUID:         plan.AuthorUID,
			AuthorName:        firstNonEmptyStr(plan.AuthorName, local.Author.Name),
			Title:             firstNonEmptyStr(plan.Title, plan.Desc, local.Title, rawID),
			Origin:            origin,
			ReasonKind:        reasonKind,
			LocalSummary:      describeLocalWorkSummary(local),
			RemoteSummary:     describeRemotePlanSummary(plan, diffDesc),
			RemoteFingerprint: fp,
			Via:               local.Via,
		})
		report.Verdict = WorkVerdictConflict
		report.Conflict = &notice
		return report
	}

	// Non-conflict item-level safe work checks.
	if planIsSingleAudio && !evalMediaIsValid(local, "audio.m4a", trustManifest) {
		addSafeWork("missing_audio")
	}
	if localNeedsRecoverableCompletion(local, plan) {
		addSafeWork("incomplete_or_missing")
	}
	if isXArticleUpgrade {
		addSafeWork("x_article_upgrade")
	}
	if plan.Site == site.X && local.Article != nil && plan.Article != nil {
		if trig := evaluateXArticleSafeWork(local, plan); trig != "" {
			addSafeWork(trig)
		}
	}
	if isSupersetEnrichment {
		addSafeWork("superset_enrichment")
	}
	if isXThreadAppend || (plan.Site == site.X && len(plan.Thread) > len(local.Thread)) {
		addSafeWork("x_thread_append")
	}
	if entityTextRepair {
		addSafeWork("weibo_text_repair")
	}
	if longTextExpansion {
		addSafeWork("long_text_expansion")
	}
	if plan.Site == site.Weibo && plan.EditCount > 0 && local.CacheStandardVersion < library.WeiboCacheStandardVersion {
		addSafeWork("weibo_edit_history")
	}
	if plan.Site == site.Weibo && weiboHasAnyLocalPlaceholderGIF(local) {
		addSafeWork("weibo_placeholder")
	}
	if len(plan.Pages) == 0 && !isPureMediaDeletion && !(plan.Site == site.X && plan.Article != nil) && opts.DownloadSettings.SaveCover && len(plan.CoverURLs) > 0 {
		if trigger := evaluateCoverSafeWork(local, plan, opts, respectChecked, trustManifest, now); trigger != "" {
			addSafeWork(trigger)
		}
	}

	// Populate Tier 0 metadata-only backfill triggers before verdict selection
	// so SafePureDeletion callers without safe media work can also run Tier 0.
	if report.DerivedLocalMediaIDs {
		report.Tier0Reasons = append(report.Tier0Reasons, "derived_media_ids")
	}
	if !report.IsPureDeletion && (local.NeedsMediaIDBackfill || library.ItemHasMissingMediaIDs(local)) && len(planAssets) > 0 {
		report.Tier0Reasons = append(report.Tier0Reasons, "missing_media_ids")
	}
	if len(local.Links) == 0 && len(plan.Links) > 0 {
		report.Tier0Reasons = append(report.Tier0Reasons, "links")
	}
	if local.Origin != nil && len(local.Origin.Links) == 0 && len(plan.OriginLinks) > 0 {
		report.Tier0Reasons = append(report.Tier0Reasons, "origin_links")
	}
	if plan.EditCount > 0 && local.EditCount == 0 {
		report.Tier0Reasons = append(report.Tier0Reasons, "edit_count")
	}
	if targetStd := library.SiteCacheStandardVersion(string(plan.Site), firstNonEmptyStr(local.Kind, plan.Kind)); targetStd > 0 && local.CacheStandardVersion < targetStd {
		report.Tier0Reasons = append(report.Tier0Reasons, "cache_standard_version")
	}

	// Authoritative non-conflict, non-degraded verdict selection.
	if report.IsSuperset {
		report.Verdict = WorkVerdictSafeSuperset
		return report
	}
	if report.IsPureDeletion {
		report.Verdict = WorkVerdictSafePureDeletion
		return report
	}
	if report.HasSafeWork() {
		report.Verdict = WorkVerdictSafeUpgrade
		return report
	}
	if len(report.Tier0Reasons) > 0 {
		report.Verdict = WorkVerdictTier0MetaOnly
		return report
	}

	report.Verdict = WorkVerdictNoOp
	return report
}

// --- Unified Classification Entrypoints (delegating directly to EvaluateWorkPlan) ---

// checkWorkPlanDegradedVsLocal enforces Invariant #2 before any file download or
// swap starts, even when mode == ConflictResolveUseRemote or ConflictResolveKeepBoth.
func checkWorkPlanDegradedVsLocal(local library.ItemMetadata, plan WorkDownloadPlan) error {
	report := EvaluateWorkPlan(local, plan, WorkEvalOptions{
		ForceOverwrite: true,
		Now:            time.Now().UTC(),
	})
	return FormatWorkDiffDegradedError(report)
}

// missingMediaIDGuardMarker appears in every conflict description written by
// the missing local media ID guard (#295).
const missingMediaIDGuardMarker = "缺少媒体标识"

// IsMissingMediaIDGuardSummary reports whether a conflict description was
// written by the missing local media ID guard.
func IsMissingMediaIDGuardSummary(summary string) bool {
	return strings.Contains(summary, missingMediaIDGuardMarker)
}

func classifyWorkPlanVsLocal(local library.ItemMetadata, plan WorkDownloadPlan, itemKey, rawID string, t *Task) (ConflictNotice, bool, error) {
	mode := plan.ConflictResolution
	src := ""
	tForce := false
	if t != nil {
		if strings.TrimSpace(t.ConflictResolution) != "" {
			mode = t.ConflictResolution
		}
		src = t.Source
		tForce = t.ForceOverwrite
	}
	forceOverwrite := effectiveForceOverwrite(nil, src, tForce, plan.ForceOverwrite)
	return classifyWorkPlanVsLocalWithMode(local, plan, itemKey, rawID, t, strings.TrimSpace(mode), forceOverwrite, settings.DownloadSettings{}, time.Now().UTC())
}

func classifyWorkPlanVsLocalWithMode(
	local library.ItemMetadata,
	plan WorkDownloadPlan,
	itemKey, rawID string,
	t *Task,
	mode string,
	forceOverwrite bool,
	cfg settings.DownloadSettings,
	now time.Time,
) (ConflictNotice, bool, error) {
	report := EvaluateWorkPlan(local, plan, WorkEvalOptions{
		ItemKey:            itemKey,
		RawID:              rawID,
		Origin:             conflictOriginFromTask(t),
		ConflictResolution: mode,
		ForceOverwrite:     forceOverwrite,
		DownloadSettings:   cfg,
		Now:                now,
	})
	if report.IsDegraded() {
		return ConflictNotice{}, false, FormatWorkDiffDegradedError(report)
	}
	if report.IsConflict() {
		return *report.Conflict, true, nil
	}
	return ConflictNotice{}, false, nil
}

// --- Unified Per-Slot Upgrade / Cover / Downgrade Evaluation ---

func evalMediaIsValid(local library.ItemMetadata, rel string, trustManifest bool) bool {
	if !trustManifest {
		return mediaIsValid(local, rel)
	}
	clean := strings.TrimSpace(rel)
	if clean == "" {
		return false
	}
	for _, mf := range local.Media {
		if mf.Path == clean || strings.EqualFold(filepath.ToSlash(mf.Path), filepath.ToSlash(clean)) {
			return true
		}
	}
	if local.DouyinVideo != nil && strings.TrimSpace(local.DouyinVideo.File) != "" {
		if local.DouyinVideo.File == clean || clean == "video.mp4" {
			return true
		}
	}
	if local.Music != nil && strings.TrimSpace(local.Music.File) != "" && local.Music.File == clean {
		return true
	}
	for _, np := range local.NotePages {
		if np.Image == clean || np.Video == clean || np.Motion == clean || np.Cover == clean {
			return true
		}
	}
	return false
}

func evalMediaIsValidOrLocallyModified(local library.ItemMetadata, rel string, trustManifest bool) bool {
	if !trustManifest {
		return mediaIsValidOrLocallyModified(local, rel)
	}
	return evalMediaIsValid(local, rel, true)
}

func evalLocalHasValidMedia(local library.ItemMetadata, trustManifest bool) bool {
	if !trustManifest {
		return localHasValidMedia(local)
	}
	mediaByPath := make(map[string]library.MediaFile, len(local.Media))
	for _, mf := range local.Media {
		if mf.Path != "" {
			mediaByPath[mf.Path] = mf
		}
		switch mf.Role {
		case "video", "image", "motion", "audio":
			if strings.TrimSpace(mf.Path) == "" {
				continue
			}
			if mf.Role == "image" && local.ItemDir != "" && isLocalWeiboPlaceholderMedia(local, mf.Path, mf.Source, mf.Width, mf.Height, mf.GIF) {
				continue
			}
			return true
		}
	}
	for _, p := range local.Parts {
		if strings.TrimSpace(p.File) != "" {
			return true
		}
	}
	if local.DouyinVideo != nil && strings.TrimSpace(local.DouyinVideo.File) != "" {
		return true
	}
	for _, np := range local.NotePages {
		if strings.TrimSpace(np.Image) != "" {
			mf := mediaByPath[np.Image]
			if local.ItemDir == "" || !isLocalWeiboPlaceholderMedia(local, np.Image, mf.Source, firstPositiveInt(mf.Width, np.Width), firstPositiveInt(mf.Height, np.Height), np.GIF || mf.GIF) {
				return true
			}
		}
		if strings.TrimSpace(np.Video) != "" || strings.TrimSpace(np.Motion) != "" {
			return true
		}
	}
	return false
}

func evalLocalHasProtectedContent(local library.ItemMetadata, trustManifest bool) bool {
	if !trustManifest {
		return localHasProtectedContent(local)
	}
	return local.Status == "complete" || evalLocalHasValidMedia(local, true)
}

func planHasAnyMediaForEval(plan WorkDownloadPlan, trustManifest bool) bool {
	if planHasAnyMediaURLs(plan) {
		return true
	}
	if trustManifest && len(plan.Pages) > 0 {
		for _, p := range plan.Pages {
			if strings.TrimSpace(p.UnavailableReason) == "" {
				return true
			}
		}
	}
	return false
}

func hasMissingItemName(missing []library.MissingRecord, item string) bool {
	for _, m := range missing {
		if m.Item == item {
			return true
		}
	}
	return false
}

func weiboSlotUnavailableInMissingEval(missing []library.MissingRecord, slotItem string) bool {
	want := strings.ToLower(strings.TrimSpace(slotItem))
	if want == "" || len(missing) == 0 {
		return false
	}
	for _, m := range missing {
		if strings.ToLower(strings.TrimSpace(m.Item)) == want &&
			strings.Contains(m.Reason, WeiboImageUnavailableReason) {
			return true
		}
	}
	return false
}

func weiboMediaSlotMissingKeyEval(role, relPath string) string {
	clean := strings.ToLower(strings.TrimSpace(filepath.ToSlash(relPath)))
	if role == "cover" {
		if strings.HasPrefix(clean, "images/") {
			if idx := parseLeadingPositiveIntEval(strings.TrimPrefix(clean, "images/")); idx > 0 {
				return fmt.Sprintf("page_%02d.cover", idx)
			}
		}
		return "cover"
	}
	if role == "image" && strings.HasPrefix(clean, "images/") {
		if idx := parseLeadingPositiveIntEval(strings.TrimPrefix(clean, "images/")); idx > 0 {
			return fmt.Sprintf("page_%02d", idx)
		}
	}
	return ""
}

func parseLeadingPositiveIntEval(s string) int {
	digits := 0
	for digits < len(s) && s[digits] >= '0' && s[digits] <= '9' {
		digits++
		if digits > 6 {
			return 0
		}
	}
	if digits == 0 {
		return 0
	}
	n, err := strconv.Atoi(s[:digits])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func parsePageMissingIndexEval(itemLower string) int {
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

func localNeedsRecoverableCompletion(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	if !library.NeedsCompletion(local) {
		return false
	}
	if len(local.Missing) == 0 {
		return true
	}
	switch plan.Site {
	case site.Douyin:
		for _, m := range local.Missing {
			itemLower := strings.ToLower(strings.TrimSpace(m.Item))
			isMusic := itemLower == "music" || strings.HasPrefix(itemLower, "music.") ||
				strings.Contains(m.Reason, "配乐") || strings.Contains(m.Reason, "版权")
			if isMusic {
				if plan.Music == nil || len(plan.Music.PlayURLs) == 0 {
					continue
				}
				return true
			}
			isUnknown := (strings.HasPrefix(itemLower, "page_") && strings.HasSuffix(itemLower, ".unknown")) ||
				strings.Contains(m.Reason, "未知") || strings.Contains(m.Reason, "暂不支持")
			if isUnknown {
				stillUnknown := true
				if idx := parsePageMissingIndexEval(itemLower); idx >= 1 && idx <= len(plan.Pages) {
					stillUnknown = strings.TrimSpace(plan.Pages[idx-1].UnknownKind) != ""
				} else {
					for _, pg := range plan.Pages {
						if strings.TrimSpace(pg.UnknownKind) == "" {
							stillUnknown = false
							break
						}
					}
				}
				if stillUnknown {
					continue
				}
				return true
			}
			return true
		}
		return false
	case site.Weibo:
		hasDownloadableHLS := len(plan.Pages) == 0 && len(plan.HLSURLs) > 0
		hasRemoteUncacheableHLS := len(plan.Pages) == 0 && (plan.HLSOnly || isWeiboPlanHLSOnly(plan)) && len(plan.HLSURLs) == 0
		hasRecoverableProgressive := len(plan.Pages) == 0 && !plan.HLSOnly && !isWeiboPlanHLSOnly(plan) && len(plan.VideoURLs) > 0
		hasRecoverableVideo := hasRecoverableProgressive || hasDownloadableHLS
		for _, pg := range plan.Pages {
			pgHLSOnly := pg.HLSOnly || isWeiboPageHLSOnly(pg)
			if pgHLSOnly && len(pg.HLSURLs) == 0 {
				hasRemoteUncacheableHLS = true
			}
			if strings.EqualFold(strings.TrimSpace(pg.Kind), "video") {
				if !pgHLSOnly && len(pg.VideoURLs) > 0 {
					hasRecoverableProgressive = true
					hasRecoverableVideo = true
				} else if len(pg.HLSURLs) > 0 {
					hasRecoverableVideo = true
				}
			}
		}
		for _, m := range local.Missing {
			if strings.Contains(m.Reason, WeiboImageUnavailableReason) {
				continue
			}
			if isEncryptedHLSMissingReason(m.Reason) {
				if hasRecoverableProgressive {
					return true
				}
				continue
			}
			if strings.Contains(m.Reason, WeiboHLSOnlyMissingReason) {
				if !hasRemoteUncacheableHLS && hasRecoverableVideo {
					return true
				}
				continue
			}
			return true
		}
		return false
	case site.X:
		hasDownloadableHLS := len(plan.Pages) == 0 && len(plan.HLSURLs) > 0
		hasRemoteUncacheableHLS := len(plan.Pages) == 0 && (plan.HLSOnly || isXPlanHLSOnly(plan)) && len(plan.HLSURLs) == 0
		hasRemoteUnavailable := false
		hasRecoverableProgressive := len(plan.Pages) == 0 && !plan.HLSOnly && !isXPlanHLSOnly(plan) && len(plan.VideoURLs) > 0
		hasRecoverableVideo := hasRecoverableProgressive || hasDownloadableHLS
		for _, pg := range plan.Pages {
			if strings.TrimSpace(pg.UnavailableReason) != "" {
				hasRemoteUnavailable = true
			}
			pgHLSOnly := pg.HLSOnly || isXPageHLSOnly(pg)
			if pgHLSOnly && len(pg.HLSURLs) == 0 {
				hasRemoteUncacheableHLS = true
			}
			k := strings.ToLower(strings.TrimSpace(pg.Kind))
			if (k == "video" || k == "gif" || k == "animated_gif") &&
				strings.TrimSpace(pg.UnavailableReason) == "" {
				if !pgHLSOnly && len(pg.VideoURLs) > 0 {
					hasRecoverableProgressive = true
					hasRecoverableVideo = true
				} else if len(pg.HLSURLs) > 0 {
					hasRecoverableVideo = true
				}
			}
		}
		for _, m := range local.Missing {
			if isEncryptedHLSMissingReason(m.Reason) {
				if hasRecoverableProgressive {
					return true
				}
				continue
			}
			if strings.Contains(m.Reason, XHLSOnlyMissingReason) {
				if !hasRemoteUncacheableHLS && hasRecoverableVideo {
					return true
				}
				continue
			}
			if hasRemoteUnavailable && strings.Contains(m.Reason, "该媒体") {
				continue
			}
			return true
		}
		return false
	default:
		return true
	}
}

func isEncryptedHLSMissingReason(reason string) bool {
	return strings.Contains(reason, "不支持加密的 HLS") || strings.Contains(reason, "不支持加密的 MP4")
}

// WeiboHasLocalPlaceholderGIF reports whether any active (non-unavailable)
// Weibo GIF image or cover slot in local resolves to a Sina expired
// placeholder GIF on disk.
func WeiboHasLocalPlaceholderGIF(local library.ItemMetadata) bool {
	if strings.TrimSpace(local.ItemDir) == "" {
		return false
	}
	var (
		checked  bool
		verified string
		vErr     error
	)
	return WeiboHasLocalPlaceholderGIFWithVerifier(local, func() (string, error) {
		if !checked {
			checked = true
			verified, vErr = library.ValidateItemDirRead(local.ItemDir)
		}
		return verified, vErr
	})
}

// WeiboHasLocalPlaceholderGIFWithVerifier is the caller-cached variant of
// WeiboHasLocalPlaceholderGIF. ensureVerified is invoked lazily at most once
// only when a candidate .gif slot exists.
func WeiboHasLocalPlaceholderGIFWithVerifier(local library.ItemMetadata, ensureVerified func() (string, error)) bool {
	if ensureVerified == nil || strings.TrimSpace(local.ItemDir) == "" {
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
		if !strings.HasSuffix(strings.ToLower(strings.TrimSpace(rel)), ".gif") {
			return false
		}
		k := gifCheckKey{rel: rel, src: src, w: w, h: h, isGIF: isGIF}
		if checked != nil && checked[k] {
			return false
		}
		verified, err := ensureVerified()
		if err != nil {
			return false
		}
		if checked == nil {
			checked = make(map[gifCheckKey]bool, 4)
		}
		checked[k] = true
		return IsWeiboLocalPlaceholderImageInVerifiedDir(verified, rel, src, w, h, isGIF)
	}
	mediaByPath := make(map[string]library.MediaFile, len(local.Media))
	for _, mf := range local.Media {
		if mf.Path != "" {
			mediaByPath[mf.Path] = mf
		}
		if mf.Role == "image" || mf.Role == "cover" {
			if slotKey := weiboMediaSlotMissingKeyEval(mf.Role, mf.Path); slotKey != "" && weiboSlotUnavailableInMissingEval(local.Missing, slotKey) {
				continue
			}
			if checkGIF(mf.Path, mf.Source, mf.Width, mf.Height, mf.GIF) {
				return true
			}
		}
	}
	for i, pg := range local.NotePages {
		idx := pg.Index
		if idx <= 0 {
			idx = i + 1
		}
		if pg.Image != "" && !weiboSlotUnavailableInMissingEval(local.Missing, fmt.Sprintf("page_%02d", idx)) {
			mf := mediaByPath[pg.Image]
			if checkGIF(pg.Image, mf.Source, firstPositiveInt(mf.Width, pg.Width), firstPositiveInt(mf.Height, pg.Height), pg.GIF || mf.GIF) {
				return true
			}
		}
		if pg.Cover != "" && !weiboSlotUnavailableInMissingEval(local.Missing, fmt.Sprintf("page_%02d.cover", idx)) {
			mf := mediaByPath[pg.Cover]
			if checkGIF(pg.Cover, mf.Source, mf.Width, mf.Height, false) {
				return true
			}
		}
	}
	return false
}

func weiboHasAnyLocalPlaceholderGIF(local library.ItemMetadata) bool {
	return WeiboHasLocalPlaceholderGIF(local)
}

func weiboCoverIsDegradedOnDisk(
	local library.ItemMetadata,
	covMF library.MediaFile,
	covRel string,
	coverURLs []string,
	videoW, videoH int,
) bool {
	if len(coverURLs) == 0 || local.CacheStandardVersion >= library.WeiboCacheStandardVersion {
		return false
	}
	if weiboSamePrimaryImageURL(covMF.Source, coverURLs) {
		return false
	}
	if strings.TrimSpace(covMF.Source) != "" && weiboImageSourceLooksCompressed(covMF.Source) {
		return true
	}
	dw, dh := covMF.Width, covMF.Height
	decoded := dw > 0 && dh > 0
	if strings.TrimSpace(local.ItemDir) != "" && strings.TrimSpace(covRel) != "" {
		if full, err := library.ResolveItemPathRead(local.ItemDir, covRel); err == nil {
			if w, h, ok := DecodeImageDimensions(full); ok {
				dw, dh, decoded = w, h, true
			} else {
				return true
			}
		}
	}
	if !decoded {
		return true
	}
	coverShort := minPositiveInt(dw, dh)
	if coverShort <= 480 {
		return true
	}
	videoShort := minPositiveInt(videoW, videoH)
	return videoShort > 0 && coverShort < videoShort
}

func weiboCoverSlotShouldAttemptUpgrade(
	local library.ItemMetadata,
	covMF library.MediaFile,
	covRel string,
	coverURLs []string,
	videoW, videoH int,
) bool {
	if len(coverURLs) == 0 || local.CacheStandardVersion >= library.WeiboCacheStandardVersion {
		return false
	}
	if weiboSamePrimaryImageURL(covMF.Source, coverURLs) {
		return false
	}
	localFull, _ := library.ResolveItemPathRead(local.ItemDir, covRel)
	return ShouldUpgradeLocalImageSlot(
		localFull, covRel, covMF.Source, covMF.Width, covMF.Height, coverURLs, 0, 0,
		ImageSlotUpgradeOptions{
			LocalCacheStandardVersion:  local.CacheStandardVersion,
			TargetCacheStandardVersion: library.WeiboCacheStandardVersion,
			UpgradeCandidate:           weiboCoverUpgradeCandidateForLocal(local.ItemDir, videoW, videoH),
		},
	)
}

func weiboLocalTextHasTruncationMarker(raw string) bool {
	trimmed := strings.TrimSpace(raw)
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
	return false
}

func weiboTextExpandsTruncatedLocal(localRaw, remoteRaw string) bool {
	trimmed := strings.TrimSpace(localRaw)
	if trimmed == "" {
		return false
	}
	if weiboLocalTextHasTruncationMarker(trimmed) {
		return true
	}
	if LooksLikeTruncatedTextPrefix(trimmed, remoteRaw) {
		return true
	}
	if utf8.RuneCountInString(strings.TrimSpace(remoteRaw)) > utf8.RuneCountInString(trimmed)+10 {
		if strings.HasSuffix(trimmed, "...") || strings.HasSuffix(trimmed, "…") {
			return true
		}
	}
	return false
}

func evaluateXArticleSafeWork(local library.ItemMetadata, plan WorkDownloadPlan) string {
	if plan.Site != site.X || local.Article == nil || plan.Article == nil {
		return ""
	}
	belowStd := local.CacheStandardVersion < library.XCacheStandardVersion
	if len(plan.Article.CoverURLs) > 0 {
		if strings.TrimSpace(local.Article.CoverRel) == "" {
			if belowStd {
				return "x_article_media"
			}
		} else {
			mf, _ := findMediaFileByPath(local.Media, local.Article.CoverRel)
			localFull, _ := library.ResolveItemPathRead(local.ItemDir, local.Article.CoverRel)
			cands := buildXImageCandidateURLs(plan.Article.CoverURLs)
			covDimensionless := plan.Article.CoverWidth <= 0 || plan.Article.CoverHeight <= 0
			if ShouldUpgradeLocalImageSlot(
				localFull, local.Article.CoverRel, mf.Source, mf.Width, mf.Height,
				cands, plan.Article.CoverWidth, plan.Article.CoverHeight,
				XImageSlotUpgradeOptions(local.CacheStandardVersion, cands, covDimensionless),
			) {
				return "x_article_cover"
			}
		}
	}
	var localImgRels []string
	for _, blk := range local.Article.Blocks {
		if rel := strings.TrimSpace(blk.MediaRel); rel != "" {
			localImgRels = append(localImgRels, rel)
		}
	}
	var remoteImgBlocks []PlannedArticleBlock
	for _, blk := range plan.Article.Blocks {
		if len(blk.ImageURLs) > 0 {
			remoteImgBlocks = append(remoteImgBlocks, blk)
		}
	}
	if belowStd && len(remoteImgBlocks) > len(localImgRels) {
		return "x_article_media"
	}
	for i := 0; i < len(localImgRels) && i < len(remoteImgBlocks); i++ {
		mf, _ := findMediaFileByPath(local.Media, localImgRels[i])
		localFull, _ := library.ResolveItemPathRead(local.ItemDir, localImgRels[i])
		cands := buildXImageCandidateURLs(remoteImgBlocks[i].ImageURLs)
		if ShouldUpgradeLocalImageSlot(
			localFull, localImgRels[i], mf.Source, mf.Width, mf.Height,
			cands, remoteImgBlocks[i].Width, remoteImgBlocks[i].Height,
			XImageSlotUpgradeOptions(local.CacheStandardVersion, cands, false),
		) {
			return "x_article_image"
		}
	}
	return ""
}

func evaluateCoverSafeWork(local library.ItemMetadata, plan WorkDownloadPlan, opts WorkEvalOptions, respectChecked, trustManifest bool, now time.Time) string {
	if plan.Site == site.Weibo && weiboSlotUnavailableInMissingEval(local.Missing, "cover") {
		return ""
	}
	var coverMF library.MediaFile
	hasValidCover := false
	for _, mf := range local.Media {
		if mf.Role == "cover" && evalMediaIsValid(local, mf.Path, trustManifest) {
			coverMF = mf
			hasValidCover = true
			break
		}
	}
	if !hasValidCover {
		switch plan.Site {
		case site.Weibo:
			if trustManifest {
				return ""
			}
			return "missing_cover"
		case site.X:
			isCardOnly := len(plan.Pages) == 0 && len(plan.VideoURLs) == 0 && !plan.HLSOnly
			if isCardOnly && local.CacheStandardVersion >= library.XCacheStandardVersion {
				return ""
			}
			return "missing_cover"
		default:
			return "missing_cover"
		}
	}
	localFull, _ := library.ResolveItemPathRead(local.ItemDir, coverMF.Path)
	switch plan.Site {
	case site.Douyin:
		if ShouldUpgradeLocalImageSlot(localFull, coverMF.Path, coverMF.Source, 0, 0, plan.CoverURLs, 0, 0, douyinImageSlotUpgradeOptions(local.CacheStandardVersion, plan.CoverURLs)) {
			return "cover_upgrade"
		}
	case site.X:
		cands := buildXImageCandidateURLs(plan.CoverURLs)
		if ShouldUpgradeLocalImageSlot(localFull, coverMF.Path, coverMF.Source, 0, 0, cands, 0, 0, XImageSlotUpgradeOptions(local.CacheStandardVersion, cands, true)) {
			return "cover_upgrade"
		}
	case site.Weibo:
		if len(plan.Pages) == 0 {
			firstURL := ""
			if len(plan.CoverURLs) > 0 {
				firstURL = plan.CoverURLs[0]
			}
			if IsWeiboLocalPlaceholderImage(local.ItemDir, coverMF.Path, firstNonEmptyStr(firstURL, coverMF.Source), coverMF.Width, coverMF.Height, coverMF.GIF || site.URLExplicitlyNamesGIFImage(coverMF.Source)) {
				return "weibo_placeholder"
			}
			vidW, vidH := plan.Width, plan.Height
			if (vidW <= 0 || vidH <= 0) && local.DouyinVideo != nil {
				vidW, vidH = local.DouyinVideo.Width, local.DouyinVideo.Height
			}
			if weiboCoverSlotShouldAttemptUpgrade(local, coverMF, coverMF.Path, plan.CoverURLs, vidW, vidH) {
				return "cover_upgrade"
			}
		}
	}
	return ""
}

func evaluateMatchedPageSafeWork(
	local library.ItemMetadata,
	lp library.NotePageRecord,
	siteID site.ID,
	p PlannedNotePage,
	pageIdx int,
	opts WorkEvalOptions,
	respectChecked bool,
	trustManifest bool,
	now time.Time,
) string {
	if lp.UnknownKind != "" && p.UnknownKind == "" {
		return "unknown_kind_resolved"
	}
	pageKind := strings.ToLower(strings.TrimSpace(p.Kind))
	if pageKind == "" {
		if len(p.VideoURLs) > 0 || len(p.OriginalURLs) > 0 {
			pageKind = "live_photo"
		} else {
			pageKind = "image"
		}
	}
	switch pageKind {
	case "image":
		if len(p.ImageURLs) > 0 && (lp.Image == "" || !evalMediaIsValid(local, lp.Image, trustManifest)) {
			return "missing_page_media"
		}
	case "live_photo", "motion":
		if len(p.ImageURLs) > 0 && (lp.Image == "" || !evalMediaIsValid(local, lp.Image, trustManifest)) {
			return "missing_page_media"
		}
		if (len(p.VideoURLs) > 0 || len(p.OriginalURLs) > 0) && (lp.Motion == "" || !evalMediaIsValid(local, lp.Motion, trustManifest)) {
			return "missing_page_media"
		}
	case "video", "gif", "animated_gif":
		if (len(p.VideoURLs) > 0 || len(p.OriginalURLs) > 0) && (lp.Video == "" || !evalMediaIsValid(local, lp.Video, trustManifest)) {
			return "missing_page_media"
		}
	}
	if siteID == site.Weibo && !opts.DisableWeiboNoWM && strings.TrimSpace(p.WatermarkFreeURL) != "" &&
		strings.TrimSpace(lp.NoWatermark) == "" && !lp.GIF && pageKind != "gif" && pageKind != "animated_gif" && pageKind != "video" {
		return "weibo_nowm"
	}
	return evaluateNotePageSlotUpgrade(local, lp, siteID, p, pageIdx, false, true, opts.DownloadSettings.SaveCover, respectChecked, trustManifest, now)
}

// evaluateNotePageSlotUpgrade is the single unified per-page upgrade predicate
// shared by both safe-work evaluation (allowLocallyModified=false,
// includeWeiboPlaceholder=true) and the missing-media-ID conflict guard
// (allowLocallyModified=true, includeWeiboPlaceholder=false).
func evaluateNotePageSlotUpgrade(
	local library.ItemMetadata,
	lp library.NotePageRecord,
	siteID site.ID,
	pp PlannedNotePage,
	pageIdx int,
	allowLocallyModified bool,
	includeWeiboPlaceholder bool,
	saveCover bool,
	respectChecked bool,
	trustManifest bool,
	now time.Time,
) string {
	isValid := func(rel string) bool {
		if allowLocallyModified {
			return evalMediaIsValidOrLocallyModified(local, rel, trustManifest)
		}
		return evalMediaIsValid(local, rel, trustManifest)
	}
	pageKind := strings.ToLower(strings.TrimSpace(pp.Kind))
	if lp.Video != "" && isValid(lp.Video) {
		switch siteID {
		case site.Douyin:
			if lp.VideoInfo != nil {
				if notePageVideoNeedsUpgradeAt(site.Douyin, "", lp.VideoInfo, pp, respectChecked, now) {
					return "video_quality"
				}
			} else if local.CacheStandardVersion < library.DouyinCacheStandardVersion {
				if len(pp.OriginalURLs) > 0 || len(pp.VideoURLs) > 0 {
					return "video_quality"
				}
			}
		case site.Weibo:
			if lp.GIF && lp.Image == "" && (pageKind == "gif" || pageKind == "animated_gif") && hasWeiboGIFCandidateURL(pp.ImageURLs) {
				return "weibo_gif"
			}
			localDV := lp.VideoInfo
			if localDV != nil {
				if localDV.File == "" && lp.Video != "" {
					cp := *localDV
					cp.File = lp.Video
					localDV = &cp
				}
			} else if !lp.GIF && pageKind == "video" && !pp.HLSOnly && len(pp.VideoURLs) > 0 {
				localDV = weiboReusableNotePageVideoInfo(local, lp)
			}
			if notePageVideoNeedsUpgradeAt(site.Weibo, local.ItemDir, localDV, pp, respectChecked, now) {
				return "video_quality"
			}
		case site.X:
			if !lp.GIF && pageKind != "gif" && pageKind != "animated_gif" && !pp.HLSOnly && len(pp.VideoURLs) > 0 {
				if lp.VideoInfo == nil {
					if local.CacheStandardVersion < library.XCacheStandardVersion {
						return "video_quality"
					}
					lw, lh := lp.Width, lp.Height
					if lw <= 0 || lh <= 0 {
						if mf, ok := findMediaFileByPath(local.Media, lp.Video); ok {
							lw, lh = mf.Width, mf.Height
						}
					}
					rw, rh := pp.effectiveVideoDims()
					if lw > 0 && lh > 0 && rw > 0 && rh > 0 && int64(rw)*int64(rh) > int64(lw)*int64(lh) {
						return "video_quality"
					}
				} else if xNotePageVideoNeedsUpgrade(lp.VideoInfo, pp) {
					return "video_quality"
				}
			}
		}
	}
	// Per-page cover upgrades on video / GIF pages.
	if len(pp.ImageURLs) > 0 {
		switch siteID {
		case site.Douyin:
			if pageKind == "video" && lp.Cover != "" && isValid(lp.Cover) {
				mf, _ := findMediaFileByPath(local.Media, lp.Cover)
				localFull, _ := library.ResolveItemPathRead(local.ItemDir, lp.Cover)
				if ShouldUpgradeLocalImageSlot(
					localFull, lp.Cover, mf.Source, 0, 0,
					pp.ImageURLs, 0, 0,
					douyinImageSlotUpgradeOptions(local.CacheStandardVersion, pp.ImageURLs),
				) {
					return "page_cover_quality"
				}
			}
		case site.Weibo:
			if pageKind == "video" && saveCover && lp.Cover != "" && isValid(lp.Cover) &&
				!weiboSlotUnavailableInMissingEval(local.Missing, fmt.Sprintf("page_%02d.cover", pageIdx)) {
				mf, _ := findMediaFileByPath(local.Media, lp.Cover)
				firstURL := pp.ImageURLs[0]
				if IsWeiboLocalPlaceholderImage(local.ItemDir, lp.Cover, firstNonEmptyStr(firstURL, mf.Source), mf.Width, mf.Height, false) {
					if includeWeiboPlaceholder {
						return "weibo_placeholder"
					}
					return ""
				}
				vidW, vidH := pp.effectiveVideoDims()
				if (vidW <= 0 || vidH <= 0) && lp.VideoInfo != nil {
					vidW, vidH = lp.VideoInfo.Width, lp.VideoInfo.Height
				}
				if pp.HLSOnly || isWeiboPageHLSOnly(pp) {
					// HLS-only partial items cannot stamp CacheStandardVersion=v6; only retry cover
					// upgrade when the local cover is genuinely compressed or <=480px on disk
					// (avoiding infinite page_cover_quality loops from sanitized empty MediaFile.Source).
					if weiboCoverIsDegradedOnDisk(local, mf, lp.Cover, pp.ImageURLs, vidW, vidH) {
						return "page_cover_quality"
					}
				} else if weiboCoverSlotShouldAttemptUpgrade(local, mf, lp.Cover, pp.ImageURLs, vidW, vidH) {
					return "page_cover_quality"
				}
			}
		case site.X:
			if pageKind == "video" || pageKind == "gif" || pageKind == "animated_gif" {
				if lp.Cover == "" {
					if !allowLocallyModified && local.CacheStandardVersion < library.XCacheStandardVersion {
						return "missing_page_cover"
					}
				} else if isValid(lp.Cover) {
					mf, _ := findMediaFileByPath(local.Media, lp.Cover)
					localFull, _ := library.ResolveItemPathRead(local.ItemDir, lp.Cover)
					cands := buildXImageCandidateURLs(pp.ImageURLs)
					if ShouldUpgradeLocalImageSlot(
						localFull, lp.Cover, mf.Source, 0, 0,
						cands, 0, 0,
						XImageSlotUpgradeOptions(local.CacheStandardVersion, cands, true),
					) {
						return "page_cover_quality"
					}
				}
			}
		}
	}
	if lp.Motion != "" && isValid(lp.Motion) && siteID == site.Douyin {
		if lp.VideoInfo != nil {
			if notePageVideoNeedsUpgradeAt(site.Douyin, "", lp.VideoInfo, pp, respectChecked, now) {
				return "motion_quality"
			}
		} else if local.CacheStandardVersion < library.DouyinCacheStandardVersion && (len(pp.OriginalURLs) > 0 || len(pp.VideoURLs) > 0) {
			return "motion_quality"
		}
	}
	if lp.Image != "" && isValid(lp.Image) && len(pp.ImageURLs) > 0 {
		mf, _ := findMediaFileByPath(local.Media, lp.Image)
		localFull, _ := library.ResolveItemPathRead(local.ItemDir, lp.Image)
		effW := firstPositiveInt(mf.Width, lp.Width)
		effH := firstPositiveInt(mf.Height, lp.Height)
		switch siteID {
		case site.Weibo:
			if weiboSlotUnavailableInMissingEval(local.Missing, fmt.Sprintf("page_%02d", pageIdx)) {
				return ""
			}
			firstURL := pp.ImageURLs[0]
			isGIF := lp.GIF || pageKind == "gif" || pageKind == "animated_gif"
			if IsWeiboLocalPlaceholderImage(local.ItemDir, lp.Image, firstURL, pp.Width, pp.Height, isGIF) {
				if includeWeiboPlaceholder {
					return "weibo_placeholder"
				}
				return ""
			}
			if (pageKind == "gif" || pageKind == "animated_gif") && !strings.EqualFold(filepath.Ext(lp.Image), ".gif") &&
				lp.Video == "" && (hasWeiboGIFCandidateURL(pp.ImageURLs) || len(pp.VideoURLs) > 0) {
				return "weibo_gif"
			}
			if weiboImageSlotShouldAttemptUpgradeOpts(local, mf, lp.Image, lp.Width, lp.Height, lp.CheckedWidth, lp.CheckedHeight, lp.CheckedReason, lp.CheckedAt, lp.CheckedRetryCount, pp.ImageURLs, pp.Width, pp.Height, false, respectChecked, now) {
				return "image_quality"
			}
		case site.Douyin:
			if ShouldUpgradeLocalImageSlot(
				localFull, lp.Image, mf.Source, effW, effH,
				pp.ImageURLs, pp.Width, pp.Height,
				douyinImageSlotUpgradeOptions(local.CacheStandardVersion, pp.ImageURLs),
			) {
				return "image_quality"
			}
		case site.X:
			cands := buildXImageCandidateURLs(pp.ImageURLs)
			if ShouldUpgradeLocalImageSlot(
				localFull, lp.Image, mf.Source, effW, effH,
				cands, pp.Width, pp.Height,
				XImageSlotUpgradeOptions(local.CacheStandardVersion, cands, false),
			) {
				return "image_quality"
			}
		}
	}
	return ""
}

// --- Unified Video Quality Comparison (Upgrade & Downgrade) ---

func normalizeComparablePageKind(siteID site.ID, rawKind string, isGIF bool) string {
	k := strings.ToLower(strings.TrimSpace(rawKind))
	switch k {
	case "live_photo", "motion":
		return "motion"
	case "animated_gif", "gif":
		if siteID == site.Weibo {
			return "image"
		}
		if siteID == site.X {
			return "video_gif"
		}
		return "gif"
	case "video":
		if isGIF {
			if siteID == site.X {
				return "video_gif"
			}
			if siteID == site.Weibo {
				return "image"
			}
		}
		return "video"
	case "unknown":
		return "unknown"
	default:
		return "image"
	}
}

func normalizedVideoResolutionTier(w, h int, labels ...string) int {
	if w > 0 && h > 0 {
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

// DetectVideoDynamicRange normalizes an HDR/Dolby Vision dynamic range marker
// from a stream dynamicRange, gear, or quality label.
func DetectVideoDynamicRange(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return ""
	}
	if strings.Contains(lower, "dolby") || strings.Contains(lower, "dvh1") || strings.Contains(lower, "dvhe") || lower == "dv" {
		return "DOLBY_VISION"
	}
	if strings.Contains(lower, "hdr10+") {
		return "HDR10+"
	}
	if strings.Contains(lower, "hdr10") {
		return "HDR10"
	}
	if strings.Contains(lower, "hlg") {
		return "HLG"
	}
	if strings.Contains(lower, "hdr") || strings.Contains(lower, "pq") {
		return "HDR"
	}
	return ""
}

// VideoDynamicRangeRank maps dynamic range / gear / quality labels to an ordered
// rank (0 = SDR, 1 = HDR/HDR10/HLG/PQ, 2 = HDR10+/Dolby Vision).
func VideoDynamicRangeRank(values ...string) int {
	best := 0
	for _, v := range values {
		lower := strings.ToLower(strings.TrimSpace(v))
		if lower == "" {
			continue
		}
		rank := 0
		if strings.Contains(lower, "dolby") || strings.Contains(lower, "dvh") || strings.Contains(lower, "hdr10+") || lower == "dv" {
			rank = 2
		} else if strings.Contains(lower, "hdr") || strings.Contains(lower, "hlg") || strings.Contains(lower, "pq") {
			rank = 1
		}
		if rank > best {
			best = rank
		}
	}
	return best
}

// ProbeWeiboLocalVideoInfo lazily inspects the on-disk MP4 for a cached Weibo
// video (without reading mdat or computing SHA-256) and returns an effective
// DouyinVideoInfo reflecting true disk dimensions, probed FPS, measured bitrate
// (when DurationSec >= 2 or local Bitrate == 0), and probed codec. When the file
// is missing or unparseable, it falls back cleanly to dv with probed == false.
func ProbeWeiboLocalVideoInfo(itemDir string, dv library.DouyinVideoInfo) (effective library.DouyinVideoInfo, inflatedBitrate bool, probed bool) {
	effective = dv
	if strings.TrimSpace(itemDir) == "" || strings.TrimSpace(dv.File) == "" {
		return effective, false, false
	}
	full, err := library.ResolveItemPath(itemDir, dv.File)
	if err != nil {
		return effective, false, false
	}
	summary, err := InspectMP4StructureContext(context.Background(), full)
	if err != nil {
		return effective, false, false
	}
	probed = true
	if summary.Width > 0 && summary.Height > 0 {
		effective.Width = summary.Width
		effective.Height = summary.Height
	}
	if summary.FPS > 0 {
		effective.FPS = summary.FPS
	}
	if summary.DurationSec >= 2 && summary.Bitrate > 0 {
		if dv.Bitrate > 0 && float64(dv.Bitrate) > float64(summary.Bitrate)*1.5 {
			inflatedBitrate = true
		}
		effective.Bitrate = summary.Bitrate
	} else if summary.Bitrate > 0 && effective.Bitrate == 0 {
		effective.Bitrate = summary.Bitrate
	}
	if codec := summaryPrimaryVideoCodec(summary); codec != "" {
		effective.Codec = codec
	}
	return effective, inflatedBitrate, true
}

// weiboReusableNotePageVideoInfo constructs an effective DouyinVideoInfo anchor
// for a local Weibo mixed-media video page so upgrade checks, non-downgrade
// guards, and reuse persistence still probe the on-disk MP4 when lp.VideoInfo
// is nil (or omits File).
func weiboReusableNotePageVideoInfo(local library.ItemMetadata, lp library.NotePageRecord) *library.DouyinVideoInfo {
	if lp.VideoInfo != nil {
		cp := *lp.VideoInfo
		if cp.File == "" && strings.TrimSpace(lp.Video) != "" {
			cp.File = lp.Video
		}
		return &cp
	}
	if strings.TrimSpace(lp.Video) == "" {
		return nil
	}
	w, h := lp.Width, lp.Height
	if w <= 0 || h <= 0 {
		if mf, ok := findMediaFileByPath(local.Media, lp.Video); ok {
			w = firstPositiveInt(w, mf.Width)
			h = firstPositiveInt(h, mf.Height)
		}
	}
	return &library.DouyinVideoInfo{
		File:   lp.Video,
		Width:  w,
		Height: h,
	}
}

// WeiboVideoInfoWithCheckedCeiling returns a copy of local with any active
// previously checked higher remote metrics folded in as an anti-loop ceiling
// for automatic upgrade checks (downgrade checks must still compare against raw
// disk metrics). Ceilings that are due for retry under WeiboCheckedShouldRetry
// are not folded in.
func WeiboVideoInfoWithCheckedCeiling(local library.DouyinVideoInfo) library.DouyinVideoInfo {
	return WeiboVideoInfoWithCheckedCeilingAt(local, time.Now().UTC())
}

// WeiboVideoInfoWithCheckedCeilingAt is the clock-explicit variant of
// WeiboVideoInfoWithCheckedCeiling.
func WeiboVideoInfoWithCheckedCeilingAt(local library.DouyinVideoInfo, now time.Time) library.DouyinVideoInfo {
	if !library.DouyinVideoHasCheckedCeiling(&local) {
		return local
	}
	if library.WeiboCheckedShouldRetry(local.CheckedReason, local.CheckedAt, local.CheckedRetryCount, now) {
		return local
	}
	ceil := local
	localPixels := int64(ceil.Width) * int64(ceil.Height)
	checkedPixels := int64(local.CheckedWidth) * int64(local.CheckedHeight)
	if checkedPixels > localPixels {
		ceil.Width = local.CheckedWidth
		ceil.Height = local.CheckedHeight
	} else if local.CheckedTier > 0 {
		curTier := normalizedVideoResolutionTier(ceil.Width, ceil.Height, ceil.QualityName, ceil.Gear)
		if local.CheckedTier > curTier {
			ceil.Width = 0
			ceil.Height = 0
			ceil.QualityName = fmt.Sprintf("%dP", local.CheckedTier)
			ceil.Gear = ceil.QualityName
		}
	}
	if VideoDynamicRangeRank(local.CheckedDynamicRange) > VideoDynamicRangeRank(ceil.DynamicRange, ceil.Gear, ceil.QualityName) {
		ceil.DynamicRange = local.CheckedDynamicRange
	}
	if local.CheckedFPS > ceil.FPS {
		ceil.FPS = local.CheckedFPS
	}
	if local.CheckedBitrate > ceil.Bitrate {
		ceil.Bitrate = local.CheckedBitrate
	}
	return ceil
}

func videoBitrateUpgrades(localBitrate, remoteBitrate int64, requireMargin bool) bool {
	if remoteBitrate <= 0 {
		return false
	}
	if localBitrate <= 0 {
		return true
	}
	if requireMargin {
		return remoteBitrate*100 > localBitrate*105
	}
	return remoteBitrate > localBitrate
}

func videoStreamSpecsNeedUpgrade(
	localW, localH, localFPS int,
	localBitrate int64,
	localQuality, localGear, localDR string,
	remoteW, remoteH, remoteFPS int,
	remoteBitrate int64,
	remoteQuality, remoteGear, remoteDR string,
	requireBitrateMargin bool,
) bool {
	localDRRank := VideoDynamicRangeRank(localDR, localGear, localQuality)
	remoteDRRank := VideoDynamicRangeRank(remoteDR, remoteGear, remoteQuality)
	sameResUpgrades := func() bool {
		if remoteDRRank > localDRRank {
			return true
		}
		if remoteDRRank < localDRRank {
			return false
		}
		if remoteFPS > 0 && (localFPS == 0 || remoteFPS > localFPS) {
			return true
		}
		if localFPS > 0 && remoteFPS > 0 && remoteFPS < localFPS {
			return false
		}
		return videoBitrateUpgrades(localBitrate, remoteBitrate, requireBitrateMargin)
	}

	localPixels := int64(localW) * int64(localH)
	remotePixels := int64(remoteW) * int64(remoteH)
	if localPixels > 0 && remotePixels > 0 {
		if remotePixels > localPixels {
			return true
		}
		if remotePixels < localPixels {
			return false
		}
		return sameResUpgrades()
	}
	// Dimension-less stream (e.g. Weibo /tv/api/component or page_info.urls without template=WxH):
	// compare normalized resolution tier first, then HDR, FPS and bitrate within the same tier.
	localTier := normalizedVideoResolutionTier(localW, localH, localQuality, localGear)
	remoteTier := normalizedVideoResolutionTier(remoteW, remoteH, remoteQuality, remoteGear)
	if localTier > 0 && remoteTier > 0 {
		if remoteTier > localTier {
			return true
		}
		if remoteTier < localTier {
			return false
		}
		return sameResUpgrades()
	}
	if localPixels == 0 {
		return sameResUpgrades()
	}
	return false
}

func originalVideoResolutionNeedsUpgrade(
	localW, localH int,
	localQuality, localGear string,
	remoteW, remoteH int,
	remoteQuality, remoteGear string,
) bool {
	localPixels := int64(localW) * int64(localH)
	remotePixels := int64(remoteW) * int64(remoteH)
	if localPixels <= 0 {
		return remotePixels > 0
	}
	if remotePixels <= 0 {
		return false
	}
	if remotePixels > localPixels {
		return true
	}
	if remotePixels < localPixels {
		return false
	}
	localTier := normalizedVideoResolutionTier(localW, localH, localQuality, localGear)
	remoteTier := normalizedVideoResolutionTier(remoteW, remoteH, remoteQuality, remoteGear)
	return localTier > 0 && remoteTier > localTier
}

func planUpgradesSingleVideo(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	return planUpgradesSingleVideoOptsAt(local, plan, true, time.Now().UTC())
}

func planUpgradesSingleVideoOpts(local library.ItemMetadata, plan WorkDownloadPlan, respectChecked bool) bool {
	return planUpgradesSingleVideoOptsAt(local, plan, respectChecked, time.Now().UTC())
}

func planUpgradesSingleVideoOptsAt(local library.ItemMetadata, plan WorkDownloadPlan, respectChecked bool, now time.Time) bool {
	return planUpgradesSingleVideoEval(local, plan, respectChecked, false, now)
}

func planUpgradesSingleVideoEval(local library.ItemMetadata, plan WorkDownloadPlan, respectChecked, trustManifest bool, now time.Time) bool {
	if !evalMediaIsValid(local, "video.mp4", trustManifest) || local.DouyinVideo == nil {
		return true
	}
	dv := *local.DouyinVideo
	if isLocalVideoCachedFromHLS(&dv) {
		return len(plan.VideoURLs) > 0 && !plan.HLSOnly
	}
	if plan.Site == site.Douyin && (strings.EqualFold(dv.Gear, douyinOriginalGear) || strings.Contains(dv.QualityName, douyinOriginalQuality)) {
		return originalVideoResolutionNeedsUpgrade(
			dv.Width, dv.Height, dv.QualityName, dv.Gear,
			plan.Width, plan.Height, plan.QualityName, plan.VideoGear,
		)
	}
	if plan.Site == site.Douyin && len(plan.OriginalURLs) > 0 &&
		(!strings.EqualFold(dv.OriginalState, "unavailable") || library.DouyinOriginalShouldRetry(&dv, now)) {
		return true
	}
	requireMargin := false
	if plan.Site == site.Weibo {
		dv, _, _ = ProbeWeiboLocalVideoInfo(local.ItemDir, dv)
		if respectChecked {
			dv = WeiboVideoInfoWithCheckedCeilingAt(dv, now)
		}
		requireMargin = true
	}
	return videoStreamSpecsNeedUpgrade(
		dv.Width, dv.Height, dv.FPS, dv.Bitrate, dv.QualityName, dv.Gear, dv.DynamicRange,
		plan.Width, plan.Height, plan.FPS, plan.Bitrate, plan.QualityName, plan.VideoGear, plan.DynamicRange,
		requireMargin,
	)
}

func xSingleVideoNeedsUpgradeEval(local library.ItemMetadata, plan WorkDownloadPlan, respectChecked, trustManifest bool, now time.Time) bool {
	if !trustManifest {
		return xSingleVideoNeedsUpgrade(local, plan)
	}
	if planUpgradesSingleVideoEval(local, plan, respectChecked, true, now) {
		return true
	}
	if local.DouyinVideo == nil || !evalMediaIsValid(local, "video.mp4", true) {
		return true
	}
	dv := local.DouyinVideo
	if isLocalVideoCachedFromHLS(dv) {
		return len(plan.VideoURLs) > 0 && !plan.HLSOnly
	}
	return xExtraVideoBitrateNeedsUpgrade(
		dv.Width, dv.Height, dv.Bitrate,
		plan.Width, plan.Height, plan.Bitrate,
		plan.QualityName, plan.VideoGear,
	)
}

func notePageVideoNeedsUpgrade(local *library.DouyinVideoInfo, remote PlannedNotePage) bool {
	return notePageVideoNeedsUpgradeAt(site.Douyin, "", local, remote, true, time.Now().UTC())
}

func notePageVideoNeedsUpgradeOpts(siteID site.ID, itemDir string, local *library.DouyinVideoInfo, remote PlannedNotePage, respectChecked bool) bool {
	return notePageVideoNeedsUpgradeAt(siteID, itemDir, local, remote, respectChecked, time.Now().UTC())
}

func notePageVideoNeedsUpgradeAt(siteID site.ID, itemDir string, local *library.DouyinVideoInfo, remote PlannedNotePage, respectChecked bool, now time.Time) bool {
	if local == nil {
		return false
	}
	dv := *local
	if isLocalVideoCachedFromHLS(&dv) {
		return len(remote.VideoURLs) > 0 && !remote.HLSOnly
	}
	remoteW, remoteH := remote.effectiveVideoDims()
	if siteID == site.Douyin && (strings.EqualFold(dv.Gear, douyinOriginalGear) || strings.Contains(dv.QualityName, douyinOriginalQuality)) {
		return originalVideoResolutionNeedsUpgrade(
			dv.Width, dv.Height, dv.QualityName, dv.Gear,
			remoteW, remoteH, remote.QualityName, remote.Gear,
		)
	}
	if siteID == site.Douyin && len(remote.OriginalURLs) > 0 &&
		(!strings.EqualFold(dv.OriginalState, "unavailable") || library.DouyinOriginalShouldRetry(&dv, now)) {
		return true
	}
	requireMargin := false
	if siteID == site.Weibo {
		dv, _, _ = ProbeWeiboLocalVideoInfo(itemDir, dv)
		if respectChecked {
			dv = WeiboVideoInfoWithCheckedCeilingAt(dv, now)
		}
		requireMargin = true
	}
	return videoStreamSpecsNeedUpgrade(
		dv.Width, dv.Height, dv.FPS, dv.Bitrate, dv.QualityName, dv.Gear, dv.DynamicRange,
		remoteW, remoteH, remote.FPS, remote.Bitrate, remote.QualityName, remote.Gear, remote.DynamicRange,
		requireMargin,
	)
}

func evaluateWeiboVideoSpecDowngrade(
	slot string,
	slotIdx int,
	isMotion, isGIF bool,
	local library.DouyinVideoInfo,
	localBytes int64,
	remoteW, remoteH, remoteFPS int,
	remoteBitrate int64,
	remoteQuality, remoteGear, remoteCodec, remoteDR string,
	remoteExpectedSize int64,
) (DowngradeDetail, bool) {
	slot = firstNonEmptyStr(slot, "视频")
	localPixels := int64(local.Width) * int64(local.Height)
	remotePixels := int64(remoteW) * int64(remoteH)
	localTier := normalizedVideoResolutionTier(local.Width, local.Height, local.QualityName, local.Gear)
	remoteTier := normalizedVideoResolutionTier(remoteW, remoteH, remoteQuality, remoteGear)
	localDR := VideoDynamicRangeRank(local.DynamicRange, local.Gear, local.QualityName)
	remoteDRRank := VideoDynamicRangeRank(remoteDR, remoteGear, remoteQuality)

	dim := ""
	if localPixels > 0 && remotePixels > 0 {
		if remotePixels < localPixels {
			dim = "分辨率"
		} else if remotePixels > localPixels {
			return DowngradeDetail{}, false
		}
	} else if localTier > 0 && remoteTier > 0 {
		if remoteTier < localTier {
			dim = "分辨率档位"
		} else if remoteTier > localTier {
			return DowngradeDetail{}, false
		}
	}
	if dim == "" {
		if remoteDRRank > localDR {
			return DowngradeDetail{}, false
		}
		if remoteDRRank < localDR {
			dim = "动态范围"
		}
	}
	if dim == "" && local.FPS > 0 && remoteFPS > 0 {
		if remoteFPS > local.FPS {
			return DowngradeDetail{}, false
		}
		if remoteFPS < local.FPS {
			dim = "帧率"
		}
	}
	if dim == "" && local.Bitrate > 0 && remoteBitrate > 0 && remoteBitrate*100 < local.Bitrate*95 {
		dim = "码率"
	}
	if dim == "" {
		return DowngradeDetail{}, false
	}

	return DowngradeDetail{
		Site:      site.Weibo,
		Slot:      slot,
		SlotIndex: slotIdx,
		IsMotion:  isMotion,
		IsGIF:     isGIF,
		Dimension: dim,
		Local: VideoStreamMetrics{
			Width:        local.Width,
			Height:       local.Height,
			FPS:          local.FPS,
			Bitrate:      local.Bitrate,
			Bytes:        localBytes,
			QualityName:  local.QualityName,
			Gear:         local.Gear,
			Codec:        local.Codec,
			DynamicRange: local.DynamicRange,
			Tier:         localTier,
		},
		Remote: VideoStreamMetrics{
			Width:        remoteW,
			Height:       remoteH,
			FPS:          remoteFPS,
			Bitrate:      remoteBitrate,
			Bytes:        remoteExpectedSize,
			QualityName:  remoteQuality,
			Gear:         remoteGear,
			Codec:        remoteCodec,
			DynamicRange: remoteDR,
			Tier:         remoteTier,
		},
	}, true
}

// CompareWeiboVideoQuality compares a local Weibo video stream against a remote
// candidate using on-disk MP4 probing (when itemDir is non-empty), raw-disk
// non-downgrade evaluation, checked-ceiling anti-loop guards, dynamic-range
// ranking, and Weibo's 5% bitrate hysteresis.
func CompareWeiboVideoQuality(itemDir string, local *library.DouyinVideoInfo, remote VideoStreamMetrics, now time.Time) (upgraded bool, downgraded bool) {
	if local == nil {
		return false, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	lc := *local
	if strings.TrimSpace(lc.File) == "" {
		lc.File = "video.mp4"
	}
	probed, _, _ := ProbeWeiboLocalVideoInfo(itemDir, lc)
	if _, down := evaluateWeiboVideoSpecDowngrade(
		"视频", 0, false, false, probed, 0,
		remote.Width, remote.Height, remote.FPS, remote.Bitrate,
		remote.QualityName, remote.Gear, remote.Codec, remote.DynamicRange, remote.Bytes,
	); down {
		return false, true
	}
	effective := WeiboVideoInfoWithCheckedCeilingAt(probed, now)
	if videoStreamSpecsNeedUpgrade(
		effective.Width, effective.Height, effective.FPS, effective.Bitrate,
		effective.QualityName, effective.Gear, effective.DynamicRange,
		remote.Width, remote.Height, remote.FPS, remote.Bitrate,
		remote.QualityName, remote.Gear, remote.DynamicRange,
		true,
	) {
		return true, false
	}
	return false, false
}

func evaluateWorkVideoSpecDowngrade(
	siteID site.ID,
	slot string,
	slotIdx int,
	isMotion, isGIF bool,
	dv library.DouyinVideoInfo,
	dispLocalW, dispLocalH int,
	localBytes int64,
	remoteW, remoteH, remoteFPS int,
	remoteBitrate, remoteExpectedSize int64,
	remoteQuality, remoteGear, remoteCodec, remoteDR string,
	hasRemoteOriginal bool,
) (DowngradeDetail, bool) {
	slot = firstNonEmptyStr(slot, "视频")
	localW := firstPositiveInt(dv.Width, dispLocalW)
	localH := firstPositiveInt(dv.Height, dispLocalH)
	localPixels := int64(localW) * int64(localH)
	remotePixels := int64(remoteW) * int64(remoteH)
	isLocalOriginal := strings.EqualFold(dv.Gear, douyinOriginalGear) || strings.Contains(dv.QualityName, douyinOriginalQuality)

	dim := ""
	switch {
	case siteID == site.Douyin && isLocalOriginal &&
		!hasRemoteOriginal && !strings.EqualFold(remoteGear, douyinOriginalGear) &&
		!(localPixels > 0 && remotePixels > localPixels):
		dim = "原画档位"
		if localPixels > 0 && remotePixels > 0 && remotePixels < localPixels {
			dim = "分辨率"
		}
	case localPixels > 0 && remotePixels > 0 && remotePixels < localPixels:
		dim = "分辨率"
	case siteID == site.X && dv.Bitrate > 0 && remoteBitrate > 0 && remoteBitrate < dv.Bitrate &&
		(remotePixels == 0 || remotePixels <= localPixels):
		dim = "码率"
	default:
		return DowngradeDetail{}, false
	}

	return DowngradeDetail{
		Site:      siteID,
		Slot:      slot,
		SlotIndex: slotIdx,
		IsMotion:  isMotion,
		IsGIF:     isGIF,
		Dimension: dim,
		Local: VideoStreamMetrics{
			Width:        localW,
			Height:       localH,
			FPS:          dv.FPS,
			Bitrate:      dv.Bitrate,
			Bytes:        localBytes,
			QualityName:  dv.QualityName,
			Gear:         dv.Gear,
			Codec:        dv.Codec,
			DynamicRange: dv.DynamicRange,
			HasOriginal:  isLocalOriginal,
		},
		Remote: VideoStreamMetrics{
			Width:        remoteW,
			Height:       remoteH,
			FPS:          remoteFPS,
			Bitrate:      remoteBitrate,
			Bytes:        remoteExpectedSize,
			QualityName:  remoteQuality,
			Gear:         remoteGear,
			Codec:        remoteCodec,
			DynamicRange: remoteDR,
			HasOriginal:  hasRemoteOriginal,
		},
	}, true
}

func evaluateSingleVideoDowngradeDerived(local library.ItemMetadata, plan WorkDownloadPlan, trustManifest bool) (DowngradeDetail, bool) {
	if !evalMediaIsValid(local, "video.mp4", trustManifest) || local.DouyinVideo == nil {
		return DowngradeDetail{}, false
	}
	if isLocalVideoCachedFromHLS(local.DouyinVideo) &&
		((plan.Site == site.X && isXPlanHLSOnly(plan)) || (plan.Site == site.Weibo && isWeiboPlanHLSOnly(plan))) {
		return DowngradeDetail{}, false
	}
	// In zero-API metadata inspection (trustManifest), Douyin API payloads omit
	// the untranscoded OriginalURLs dimensions and only advertise the transcoded
	// fallback VOD stream; do not falsely classify an item as degraded while
	// OriginalURLs is still present.
	if trustManifest && plan.Site == site.Douyin && len(plan.OriginalURLs) > 0 {
		return DowngradeDetail{}, false
	}
	dv := *local.DouyinVideo
	// Only enforce stream downgrade when referring to the same underlying video identity.
	lID := library.SingleVideoMediaID(local)
	pID := library.SanitizeMediaToken(plan.MediaID)
	if lID != "" && library.MediaIDsConflict(string(plan.Site), lID, pID, planSingleVideoRemoteURLs(plan)...) {
		return DowngradeDetail{}, false
	}
	if durationChangedSubstantively(local.Duration, plan.DurationSec) {
		return DowngradeDetail{}, false
	}
	rel := firstNonEmptyStr(dv.File, "video.mp4")
	var localBytes int64
	if mf, ok := findMediaFileByPath(local.Media, rel); ok {
		localBytes = mf.Bytes
	}
	if plan.Site == site.Weibo {
		dv, _, _ = ProbeWeiboLocalVideoInfo(local.ItemDir, dv)
		if dv.Width <= 0 || dv.Height <= 0 {
			dv.Width, dv.Height = localVideoDimsForDegraded(local, &dv, rel, 0, 0)
		}
		return evaluateWeiboVideoSpecDowngrade(
			"视频", 0, false, false, dv, localBytes,
			plan.Width, plan.Height, plan.FPS, plan.Bitrate,
			plan.QualityName, plan.VideoGear, plan.Codec, plan.DynamicRange, plan.ExpectedSize,
		)
	}
	dispW, dispH := localVideoDimsForDegraded(local, &dv, rel, 0, 0)
	return evaluateWorkVideoSpecDowngrade(
		plan.Site, "视频", 0, false, false, dv, dispW, dispH, localBytes,
		plan.Width, plan.Height, plan.FPS, plan.Bitrate, plan.ExpectedSize,
		plan.QualityName, plan.VideoGear, plan.Codec, plan.DynamicRange, len(plan.OriginalURLs) > 0,
	)
}

func evaluateVideoPageDowngrade(
	local library.ItemMetadata,
	lp library.NotePageRecord,
	siteID site.ID,
	page PlannedNotePage,
	pageIdx int,
	isMotion bool,
	isGIF bool,
) (DowngradeDetail, bool) {
	if lp.VideoInfo == nil {
		return DowngradeDetail{}, false
	}
	if isLocalVideoCachedFromHLS(lp.VideoInfo) &&
		((siteID == site.X && (page.HLSOnly || isXPageHLSOnly(page))) ||
			(siteID == site.Weibo && (page.HLSOnly || isWeiboPageHLSOnly(page)))) {
		return DowngradeDetail{}, false
	}
	rel := lp.Video
	if isMotion {
		rel = lp.Motion
	}
	var localBytes int64
	if rel != "" {
		if mf, ok := findMediaFileByPath(local.Media, rel); ok {
			localBytes = mf.Bytes
		}
	}
	fallbackW, fallbackH := lp.Width, lp.Height
	if isMotion {
		fallbackW, fallbackH = 0, 0
	}
	dispW, dispH := localVideoDimsForDegraded(local, lp.VideoInfo, rel, fallbackW, fallbackH)
	return evaluateVideoPageDowngradeFull(siteID, local.ItemDir, lp.VideoInfo, dispW, dispH, localBytes, page, pageIdx, isMotion, isGIF)
}

func evaluateVideoPageDowngradeFull(
	siteID site.ID,
	itemDir string,
	local *library.DouyinVideoInfo,
	dispW, dispH int,
	localBytes int64,
	page PlannedNotePage,
	pageIdx int,
	isMotion bool,
	isGIF bool,
) (DowngradeDetail, bool) {
	if local == nil {
		return DowngradeDetail{}, false
	}
	slot := formatNotePageSlotLabel(siteID, pageIdx, isMotion, isGIF)
	dv := *local
	pageW, pageH := page.effectiveVideoDims()
	if siteID == site.Weibo {
		dv, _, _ = ProbeWeiboLocalVideoInfo(itemDir, dv)
		if dv.Width <= 0 || dv.Height <= 0 {
			dv.Width = firstPositiveInt(dv.Width, dispW)
			dv.Height = firstPositiveInt(dv.Height, dispH)
		}
		return evaluateWeiboVideoSpecDowngrade(
			slot, pageIdx, isMotion, isGIF, dv, localBytes,
			pageW, pageH, page.FPS, page.Bitrate,
			page.QualityName, page.Gear, page.Codec, page.DynamicRange, page.ExpectedSize,
		)
	}
	return evaluateWorkVideoSpecDowngrade(
		siteID, slot, pageIdx, isMotion, isGIF, dv, dispW, dispH, localBytes,
		pageW, pageH, page.FPS, page.Bitrate, page.ExpectedSize,
		page.QualityName, page.Gear, page.Codec, page.DynamicRange, len(page.OriginalURLs) > 0,
	)
}

func buildXSingleHLSOnlyDowngrade(local library.ItemMetadata, plan WorkDownloadPlan) DowngradeDetail {
	return buildSingleHLSOnlyDowngrade(site.X, local, plan)
}

func buildSingleHLSOnlyDowngrade(siteID site.ID, local library.ItemMetadata, plan WorkDownloadPlan) DowngradeDetail {
	var dv library.DouyinVideoInfo
	if local.DouyinVideo != nil {
		dv = *local.DouyinVideo
	}
	rel := firstNonEmptyStr(dv.File, "video.mp4")
	lw, lh := localVideoDimsForDegraded(local, local.DouyinVideo, rel, 0, 0)
	var localBytes int64
	localDur := local.Duration
	if mf, ok := findMediaFileByPath(local.Media, rel); ok {
		localBytes = mf.Bytes
		if localDur <= 0 {
			localDur = mf.Duration
		}
	}
	return DowngradeDetail{
		Site:      siteID,
		Slot:      "视频",
		SlotIndex: 0,
		Dimension: "传输格式",
		HLSOnly:   true,
		Local: VideoStreamMetrics{
			Width:       lw,
			Height:      lh,
			FPS:         dv.FPS,
			Bitrate:     dv.Bitrate,
			Bytes:       localBytes,
			DurationSec: localDur,
			QualityName: dv.QualityName,
			Gear:        dv.Gear,
			Codec:       dv.Codec,
		},
		Remote: VideoStreamMetrics{
			Width:       plan.Width,
			Height:      plan.Height,
			FPS:         plan.FPS,
			Bitrate:     plan.Bitrate,
			Bytes:       plan.ExpectedSize,
			DurationSec: plan.DurationSec,
			QualityName: plan.QualityName,
			Gear:        plan.VideoGear,
			Codec:       plan.Codec,
			HLSOnly:     true,
		},
	}
}

func buildXPageHLSOnlyDowngrade(local library.ItemMetadata, lp library.NotePageRecord, p PlannedNotePage, pageIdx int, isGIF bool) DowngradeDetail {
	return buildPageHLSOnlyDowngrade(site.X, local, lp, p, pageIdx, isGIF)
}

func buildPageHLSOnlyDowngrade(siteID site.ID, local library.ItemMetadata, lp library.NotePageRecord, p PlannedNotePage, pageIdx int, isGIF bool) DowngradeDetail {
	var dv library.DouyinVideoInfo
	if lp.VideoInfo != nil {
		dv = *lp.VideoInfo
	}
	lw, lh := localVideoDimsForDegraded(local, lp.VideoInfo, lp.Video, lp.Width, lp.Height)
	var localBytes int64
	localDur := lp.Duration
	if lp.Video != "" {
		if mf, ok := findMediaFileByPath(local.Media, lp.Video); ok {
			localBytes = mf.Bytes
			if localDur <= 0 {
				localDur = mf.Duration
			}
		}
	}
	rw, rh := p.effectiveVideoDims()
	slot := formatNotePageSlotLabel(siteID, pageIdx, false, isGIF)
	return DowngradeDetail{
		Site:      siteID,
		Slot:      slot,
		SlotIndex: pageIdx,
		IsGIF:     isGIF,
		Dimension: "传输格式",
		HLSOnly:   true,
		Local: VideoStreamMetrics{
			Width:       lw,
			Height:      lh,
			FPS:         dv.FPS,
			Bitrate:     dv.Bitrate,
			Bytes:       localBytes,
			DurationSec: localDur,
			QualityName: dv.QualityName,
			Gear:        dv.Gear,
			Codec:       dv.Codec,
		},
		Remote: VideoStreamMetrics{
			Width:       rw,
			Height:      rh,
			FPS:         p.FPS,
			Bitrate:     p.Bitrate,
			Bytes:       p.ExpectedSize,
			DurationSec: p.DurationSec,
			QualityName: p.QualityName,
			Gear:        p.Gear,
			Codec:       p.Codec,
			HLSOnly:     true,
		},
	}
}

func buildXSingleHLSOnlyReason(local library.ItemMetadata, plan WorkDownloadPlan) qualityDowngradeReason {
	return buildSingleHLSOnlyReason(site.X, local, plan)
}

func buildSingleHLSOnlyReason(siteID site.ID, local library.ItemMetadata, plan WorkDownloadPlan) qualityDowngradeReason {
	return formatDowngradeDetail(buildSingleHLSOnlyDowngrade(siteID, local, plan))
}

func buildXPageHLSOnlyReason(local library.ItemMetadata, lp library.NotePageRecord, p PlannedNotePage, pageIdx int, isGIF bool) qualityDowngradeReason {
	return buildPageHLSOnlyReason(site.X, local, lp, p, pageIdx, isGIF)
}

func buildPageHLSOnlyReason(siteID site.ID, local library.ItemMetadata, lp library.NotePageRecord, p PlannedNotePage, pageIdx int, isGIF bool) qualityDowngradeReason {
	return formatDowngradeDetail(buildPageHLSOnlyDowngrade(siteID, local, lp, p, pageIdx, isGIF))
}

func weiboVideoSpecDowngradeReason(
	slot string,
	local library.DouyinVideoInfo,
	localBytes int64,
	remoteW, remoteH, remoteFPS int,
	remoteBitrate int64,
	remoteQuality, remoteGear, remoteCodec, remoteDR string,
	remoteExpectedSize int64,
) (qualityDowngradeReason, bool) {
	detail, ok := evaluateWeiboVideoSpecDowngrade(
		slot, 0, false, false, local, localBytes,
		remoteW, remoteH, remoteFPS, remoteBitrate,
		remoteQuality, remoteGear, remoteCodec, remoteDR, remoteExpectedSize,
	)
	if !ok {
		return qualityDowngradeReason{}, false
	}
	return formatDowngradeDetail(detail), true
}

func workVideoDowngradeReason(
	siteID site.ID,
	slot string,
	dv library.DouyinVideoInfo,
	dispLocalW, dispLocalH int,
	localBytes int64,
	remoteW, remoteH, remoteFPS int,
	remoteBitrate, remoteExpectedSize int64,
	remoteQuality, remoteGear, remoteCodec, remoteDR string,
	hasRemoteOriginal bool,
) (qualityDowngradeReason, bool) {
	detail, ok := evaluateWorkVideoSpecDowngrade(
		siteID, slot, 0, false, false, dv, dispLocalW, dispLocalH, localBytes,
		remoteW, remoteH, remoteFPS, remoteBitrate, remoteExpectedSize,
		remoteQuality, remoteGear, remoteCodec, remoteDR, hasRemoteOriginal,
	)
	if !ok {
		return qualityDowngradeReason{}, false
	}
	return formatDowngradeDetail(detail), true
}

func weiboVideoSpecDowngrades(
	local library.DouyinVideoInfo,
	remoteW, remoteH, remoteFPS int,
	remoteBitrate int64,
	remoteQuality, remoteGear, remoteDR string,
) bool {
	_, ok := evaluateWeiboVideoSpecDowngrade("视频", 0, false, false, local, 0, remoteW, remoteH, remoteFPS, remoteBitrate, remoteQuality, remoteGear, "", remoteDR, 0)
	return ok
}

func singleVideoIsDowngraded(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	local = withDerivedLocalMediaIDs(local)
	_, ok := evaluateSingleVideoDowngradeDerived(local, plan, false)
	return ok
}

func videoPageDowngradesLocalInfo(siteID site.ID, local *library.DouyinVideoInfo, page PlannedNotePage) bool {
	return videoPageDowngradesLocalInfoInDir(siteID, "", local, page)
}

func videoPageDowngradesLocalInfoInDir(siteID site.ID, itemDir string, local *library.DouyinVideoInfo, page PlannedNotePage) bool {
	if local == nil {
		return false
	}
	isMotion := strings.EqualFold(page.Kind, "live_photo") || strings.EqualFold(page.Kind, "motion")
	isGIF := strings.EqualFold(page.Kind, "gif") || strings.EqualFold(page.Kind, "animated_gif")
	pageIdx := page.Index
	if pageIdx <= 0 {
		pageIdx = 1
	}
	_, ok := evaluateVideoPageDowngradeFull(siteID, itemDir, local, local.Width, local.Height, 0, page, pageIdx, isMotion, isGIF)
	return ok
}

// pageVideoSlotReusedUntouchedOnSafeUpgrade reports whether a verified local
// Douyin multi-page "original" video or LivePhoto motion clip whose probed
// MP4 dimensions exceed Douyin's transcoded bit_rate[] dimensions while
// OriginalURLs is still present will be copied untouched from local V1 during
// a safe non-conflict, non-forceOverwrite upgrade.
func pageVideoSlotReusedUntouchedOnSafeUpgrade(
	local library.ItemMetadata,
	lp library.NotePageRecord,
	siteID site.ID,
	p PlannedNotePage,
	trustManifest bool,
	now time.Time,
) bool {
	if siteID != site.Douyin || len(local.NotePages) == 0 || len(p.OriginalURLs) == 0 {
		return false
	}
	localFile := ""
	switch {
	case lp.Video != "" && evalMediaIsValid(local, lp.Video, trustManifest):
		localFile = lp.Video
	case lp.Motion != "" && evalMediaIsValid(local, lp.Motion, trustManifest):
		localFile = lp.Motion
	default:
		return false
	}
	if localFile == "" || lp.VideoInfo == nil {
		return false
	}
	isLocalOriginal := strings.EqualFold(lp.VideoInfo.Gear, douyinOriginalGear) ||
		strings.Contains(lp.VideoInfo.QualityName, douyinOriginalQuality)
	if !isLocalOriginal {
		return false
	}
	return !notePageVideoNeedsUpgradeAt(site.Douyin, "", lp.VideoInfo, p, true, now)
}

func allDowngradesReusedUntouched(details []DowngradeDetail) bool {
	if len(details) == 0 {
		return false
	}
	for _, d := range details {
		if !d.ReusedUntouched {
			return false
		}
	}
	return true
}

func localVideoDimsForDegraded(local library.ItemMetadata, videoInfo *library.DouyinVideoInfo, rel string, fallbackW, fallbackH int) (int, int) {
	w, h := 0, 0
	if videoInfo != nil {
		w, h = videoInfo.Width, videoInfo.Height
	}
	w = firstPositiveInt(w, fallbackW)
	h = firstPositiveInt(h, fallbackH)
	if (w <= 0 || h <= 0) && rel != "" {
		if mf, ok := findMediaFileByPath(local.Media, rel); ok {
			w = firstPositiveInt(w, mf.Width)
			h = firstPositiveInt(h, mf.Height)
		}
	}
	return w, h
}

// --- Media ID Derivation, Structural Matching, and Slot Lookup ---

func withDerivedLocalMediaIDs(local library.ItemMetadata) library.ItemMetadata {
	derived, _ := withDerivedLocalMediaIDsChanged(local)
	return derived
}

func withDerivedLocalMediaIDsChanged(local library.ItemMetadata) (library.ItemMetadata, bool) {
	if !library.IsMediaIDProtectedSite(local.Site) {
		return local, false
	}
	cp := local
	if len(local.AssetIDs) > 0 {
		cp.AssetIDs = append([]string(nil), local.AssetIDs...)
	}
	if local.DouyinVideo != nil {
		dv := *local.DouyinVideo
		cp.DouyinVideo = &dv
	}
	if len(local.NotePages) > 0 {
		cp.NotePages = make([]library.NotePageRecord, len(local.NotePages))
		for i, np := range local.NotePages {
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

func buildPlanAssetIDs(plan WorkDownloadPlan) []string {
	if len(plan.AssetIDs) > 0 {
		var out []string
		for _, raw := range plan.AssetIDs {
			if tok := library.SanitizeMediaToken(raw); tok != "" {
				out = append(out, tok)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	var derived []string
	if tok := library.SanitizeMediaToken(plan.MediaID); tok != "" {
		derived = append(derived, tok)
	}
	for _, p := range plan.Pages {
		if tok := library.SanitizeMediaToken(p.MediaID); tok != "" {
			derived = append(derived, tok)
		}
	}
	if plan.Article != nil {
		for _, blk := range plan.Article.Blocks {
			if tok := library.SanitizeMediaToken(blk.MediaID); tok != "" {
				derived = append(derived, tok)
			}
		}
	}
	return derived
}

func planHasAnyMediaURLs(plan WorkDownloadPlan) bool {
	if len(plan.OriginalURLs) > 0 || len(plan.VideoURLs) > 0 || len(plan.HLSURLs) > 0 || (plan.AudioOnly && len(plan.AudioURLs) > 0) {
		return true
	}
	for _, p := range plan.Pages {
		if len(p.ImageURLs) > 0 || len(p.VideoURLs) > 0 || len(p.HLSURLs) > 0 || len(p.OriginalURLs) > 0 {
			return true
		}
	}
	if plan.Article != nil {
		if len(plan.Article.CoverURLs) > 0 {
			return true
		}
		for _, blk := range plan.Article.Blocks {
			if len(blk.ImageURLs) > 0 {
				return true
			}
		}
	}
	return false
}

func planSingleVideoRemoteURLs(plan WorkDownloadPlan) []string {
	total := len(plan.VideoURLs) + len(plan.OriginalURLs) + len(plan.CoverURLs)
	if total == 0 {
		return nil
	}
	out := make([]string, 0, total)
	out = append(out, plan.VideoURLs...)
	out = append(out, plan.OriginalURLs...)
	out = append(out, plan.CoverURLs...)
	return out
}

func localMediaDurationCorroboratesPlan(local library.ItemMetadata, relPath string, localDurSec, planDurSec int, expectedSize, expectedBitrateBps int64) bool {
	if localDurSec <= 0 || planDurSec <= 0 || expectedSize <= 0 || expectedBitrateBps <= 0 {
		return false
	}
	cleanRel := filepath.ToSlash(strings.TrimSpace(relPath))
	if cleanRel == "" {
		return false
	}
	for _, mf := range local.Media {
		if mf.Bytes > 0 && strings.EqualFold(filepath.ToSlash(strings.TrimSpace(mf.Path)), cleanRel) {
			return DurationCorroboratedByManifest(float64(localDurSec), float64(planDurSec), mf.Bytes, expectedSize, expectedBitrateBps)
		}
	}
	return false
}

func planPageRemoteURLs(pp PlannedNotePage) []string {
	total := len(pp.ImageURLs) + len(pp.VideoURLs) + len(pp.OriginalURLs)
	if total == 0 {
		return nil
	}
	out := make([]string, 0, total)
	out = append(out, pp.ImageURLs...)
	out = append(out, pp.VideoURLs...)
	out = append(out, pp.OriginalURLs...)
	return out
}

func planAssetsMatchLocalAssets(siteID site.ID, local library.ItemMetadata, plan WorkDownloadPlan, planAssets []string) bool {
	comparePlanAssets := planAssets
	if local.Article != nil && plan.Article != nil &&
		len(local.NotePages) > 0 && len(local.NotePages) == len(plan.Pages) &&
		len(local.AssetIDs) == len(local.NotePages) && len(planAssets) > len(plan.Pages) {
		comparePlanAssets = planAssets[:len(plan.Pages)]
	}
	if len(local.AssetIDs) != len(comparePlanAssets) {
		return false
	}
	for i := range local.AssetIDs {
		var remURLs []string
		if i < len(plan.Pages) {
			remURLs = planPageRemoteURLs(plan.Pages[i])
		} else if len(plan.Pages) == 0 && i == 0 {
			remURLs = planSingleVideoRemoteURLs(plan)
		}
		if !library.MediaIDsMatch(string(siteID), local.AssetIDs[i], comparePlanAssets[i], remURLs...) {
			return false
		}
	}
	return true
}

func localSingleVideoWouldBeReplacedByPlanAt(local library.ItemMetadata, plan WorkDownloadPlan, respectChecked, trustManifest bool, now time.Time) bool {
	if !evalMediaIsValidOrLocallyModified(local, "video.mp4", trustManifest) {
		return false
	}
	if plan.Site == site.Weibo && weiboHasAnyLocalPlaceholderGIF(local) {
		return false
	}
	if planUpgradesSingleVideoEval(local, plan, respectChecked, trustManifest, now) {
		return true
	}
	if plan.Site == site.X && xSingleVideoNeedsUpgradeEval(local, plan, respectChecked, trustManifest, now) {
		return true
	}
	return false
}

func localSingleVideoDimsDifferFromPlan(local library.ItemMetadata, plan WorkDownloadPlan, trustManifest bool) bool {
	if local.DouyinVideo == nil || !evalMediaIsValidOrLocallyModified(local, "video.mp4", trustManifest) {
		return false
	}
	if plan.Width <= 0 || plan.Height <= 0 {
		return false
	}
	lw, lh := local.DouyinVideo.Width, local.DouyinVideo.Height
	if lw <= 0 || lh <= 0 {
		if mf, ok := findMediaFileByPath(local.Media, "video.mp4"); ok {
			lw = firstPositiveInt(lw, mf.Width)
			lh = firstPositiveInt(lh, mf.Height)
		}
	}
	if lw <= 0 || lh <= 0 {
		return false
	}
	return lw != plan.Width || lh != plan.Height
}

func localPageHasValidNonPlaceholderMedia(local library.ItemMetadata, lp library.NotePageRecord, siteID site.ID, pp PlannedNotePage, trustManifest bool) bool {
	if lp.Video != "" && evalMediaIsValidOrLocallyModified(local, lp.Video, trustManifest) {
		return true
	}
	if lp.Motion != "" && evalMediaIsValidOrLocallyModified(local, lp.Motion, trustManifest) {
		return true
	}
	if lp.Image != "" && evalMediaIsValidOrLocallyModified(local, lp.Image, trustManifest) {
		if siteID == site.Weibo {
			firstURL := ""
			if len(pp.ImageURLs) > 0 {
				firstURL = pp.ImageURLs[0]
			}
			isGIF := lp.GIF || strings.EqualFold(pp.Kind, "gif") || strings.EqualFold(pp.Kind, "animated_gif")
			if IsWeiboLocalPlaceholderImage(local.ItemDir, lp.Image, firstURL, pp.Width, pp.Height, isGIF) {
				return false
			}
		}
		return true
	}
	return false
}

func localPageDimsDifferFromPlan(local library.ItemMetadata, lp library.NotePageRecord, siteID site.ID, pp PlannedNotePage, trustManifest bool) bool {
	lKind := normalizeComparablePageKind(siteID, lp.Kind, lp.GIF)
	if lKind == "video" {
		rw, rh := pp.effectiveVideoDims()
		if rw <= 0 || rh <= 0 {
			return false
		}
		lw, lh := 0, 0
		if lp.VideoInfo != nil {
			lw, lh = lp.VideoInfo.Width, lp.VideoInfo.Height
		}
		lw = firstPositiveInt(lw, lp.Width)
		lh = firstPositiveInt(lh, lp.Height)
		if (lw <= 0 || lh <= 0) && lp.Video != "" {
			if mf, ok := findMediaFileByPath(local.Media, lp.Video); ok {
				lw = firstPositiveInt(lw, mf.Width)
				lh = firstPositiveInt(lh, mf.Height)
			}
		}
		return lw > 0 && lh > 0 && (lw != rw || lh != rh)
	}
	if lp.Image == "" || pp.Width <= 0 || pp.Height <= 0 || !evalMediaIsValidOrLocallyModified(local, lp.Image, trustManifest) {
		return false
	}
	mf, _ := findMediaFileByPath(local.Media, lp.Image)
	mw := firstPositiveInt(lp.Width, mf.Width)
	mh := firstPositiveInt(lp.Height, mf.Height)
	var dw, dh int
	if local.ItemDir != "" {
		if full, err := library.ResolveItemPathRead(local.ItemDir, lp.Image); err == nil {
			if w, h, ok := DecodeImageDimensions(full); ok {
				dw, dh = w, h
			}
		}
	}
	if mw <= 0 && mh <= 0 && dw <= 0 && dh <= 0 {
		return false
	}
	if mw > 0 && mh > 0 && mw == pp.Width && mh == pp.Height {
		return false
	}
	if dw > 0 && dh > 0 && dw == pp.Width && dh == pp.Height {
		return false
	}
	return true
}

// isSafeSupersetMediaEnrichment reports whether plan non-destructively adds
// media while preserving every existing local media item in order without
// replacement or deletion (DEC-102: applies at any CacheStandardVersion).
func isSafeSupersetMediaEnrichment(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	return isSafeSupersetMediaEnrichmentDerived(withDerivedLocalMediaIDs(local), plan, false)
}

func isSafeSupersetMediaEnrichmentDerived(local library.ItemMetadata, plan WorkDownloadPlan, trustManifest bool) bool {
	planIsSingleAudio := len(plan.Pages) == 0 && plan.AudioOnly && len(plan.AudioURLs) > 0
	planIsSingleVideo := len(plan.Pages) == 0 && !planIsSingleAudio && (len(plan.VideoURLs) > 0 || len(plan.OriginalURLs) > 0)
	localIsSingleAudio := len(local.NotePages) == 0 && local.DouyinVideo == nil &&
		((local.Music != nil && strings.TrimSpace(local.Music.File) != "") || evalMediaIsValid(local, "audio.m4a", trustManifest))
	localHasRealVideo := local.DouyinVideo != nil && strings.TrimSpace(local.DouyinVideo.File) != ""
	if !localHasRealVideo {
		for _, mf := range local.Media {
			if mf.Role == "video" && strings.TrimSpace(mf.Path) != "" {
				localHasRealVideo = true
				break
			}
		}
	}
	localIsSingleVideo := len(local.NotePages) == 0 && !localIsSingleAudio && (localHasRealVideo || (!planIsSingleAudio && local.Kind == "video"))

	// Case 1: local had zero media pages and no single video (or an X Article
	// whose only local files were article images with 0 NotePages); plan now extracts media.
	if !localIsSingleVideo && !localIsSingleAudio && len(local.NotePages) == 0 &&
		(!evalLocalHasValidMedia(local, trustManifest) || (plan.Site == site.X && local.Article != nil && plan.Article != nil)) {
		return len(plan.Pages) > 0 || planIsSingleVideo || planIsSingleAudio
	}

	// Case 2: local had a single video; plan now expands to multi-page media containing that exact video.
	if localIsSingleVideo && len(plan.Pages) > 1 {
		for _, pp := range plan.Pages {
			if localSingleVideoMatchesPlanPage(local, plan.Site, pp) {
				return true
			}
		}
		return false
	}

	// Case 3: local had N note pages; plan has M > N pages containing all N local pages in order.
	if len(local.NotePages) == 0 || len(plan.Pages) <= len(local.NotePages) {
		return false
	}
	pIdx := 0
	for i, lp := range local.NotePages {
		matched := false
		for pIdx < len(plan.Pages) {
			pp := plan.Pages[pIdx]
			pIdx++
			if localPageMatchesPlanPage(local, i, lp, plan.Site, pp) {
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

func localPageMatchesPlanSingleVideo(local library.ItemMetadata, localIdx int, lp library.NotePageRecord, plan WorkDownloadPlan) bool {
	lKind := normalizeComparablePageKind(plan.Site, lp.Kind, lp.GIF)
	if lKind != "video" {
		return false
	}
	lID := library.NotePageMediaID(local, localIdx)
	pID := library.SanitizeMediaToken(plan.MediaID)
	remURLs := planSingleVideoRemoteURLs(plan)
	if lID != "" {
		return library.MediaIDsMatch(string(plan.Site), lID, pID, remURLs...)
	}
	if library.IsMediaIDProtectedSite(string(plan.Site)) && pID != "" {
		return false
	}
	if lp.Duration > 0 && plan.DurationSec > 0 {
		return !durationChangedSubstantively(lp.Duration, plan.DurationSec)
	}
	return false
}

// matchWorkPlanPureDeletion reports whether plan's non-empty media is a strict
// ordered subset of local.NotePages (DEC-102: author deleted some media items
// while leaving all remaining items unchanged). Returns the matched local page
// index in local.NotePages for each remote item.
func matchWorkPlanPureDeletion(local library.ItemMetadata, plan WorkDownloadPlan) ([]int, bool) {
	return matchWorkPlanPureDeletionDerived(withDerivedLocalMediaIDs(local), plan)
}

func matchWorkPlanPureDeletionDerived(local library.ItemMetadata, plan WorkDownloadPlan) ([]int, bool) {
	if len(local.NotePages) == 0 {
		return nil, false
	}
	// Case A: multi-page NotePages reduced to fewer (non-empty) NotePages.
	if len(plan.Pages) > 0 && len(plan.Pages) < len(local.NotePages) {
		matched := make([]int, len(plan.Pages))
		lIdx := 0
		for i, pp := range plan.Pages {
			found := false
			for lIdx < len(local.NotePages) {
				cur := lIdx
				lIdx++
				if localPageMatchesPlanPage(local, cur, local.NotePages[cur], plan.Site, pp) {
					matched[i] = cur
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
	// Case B: mixed NotePages reduced to a single video that matches one existing local video page.
	if len(local.NotePages) > 1 && len(plan.Pages) == 0 && (len(plan.VideoURLs) > 0 || len(plan.OriginalURLs) > 0) {
		for lIdx, lp := range local.NotePages {
			if localPageMatchesPlanSingleVideo(local, lIdx, lp, plan) {
				return []int{lIdx}, true
			}
		}
	}
	return nil, false
}

func localSingleVideoMatchesPlanPage(local library.ItemMetadata, siteID site.ID, pp PlannedNotePage) bool {
	pKind := normalizeComparablePageKind(siteID, pp.Kind, strings.EqualFold(pp.Kind, "gif") || strings.EqualFold(pp.Kind, "animated_gif"))
	if pKind != "video" {
		return false
	}
	lID := library.SingleVideoMediaID(local)
	pID := library.SanitizeMediaToken(pp.MediaID)
	remURLs := planPageRemoteURLs(pp)
	if lID != "" {
		return library.MediaIDsMatch(string(siteID), lID, pID, remURLs...)
	}
	if library.IsMediaIDProtectedSite(string(siteID)) && pID != "" {
		return false
	}
	if local.Duration > 0 && pp.DurationSec > 0 {
		return !durationChangedSubstantively(local.Duration, pp.DurationSec)
	}
	return false
}

func localPageSourceKey(local library.ItemMetadata, lp library.NotePageRecord) string {
	paths := []string{lp.Image, lp.Video, lp.Cover}
	for _, want := range paths {
		if strings.TrimSpace(want) == "" {
			continue
		}
		for _, mf := range local.Media {
			if mf.Path == want && strings.TrimSpace(mf.Source) != "" {
				return bilibiliSourceKey(mf.Source)
			}
		}
	}
	return ""
}

func localPageMatchesPlanPage(local library.ItemMetadata, localIdx int, lp library.NotePageRecord, siteID site.ID, pp PlannedNotePage) bool {
	lKind := normalizeComparablePageKind(siteID, lp.Kind, lp.GIF)
	pKind := normalizeComparablePageKind(siteID, pp.Kind, strings.EqualFold(pp.Kind, "gif") || strings.EqualFold(pp.Kind, "animated_gif"))
	livePhotoOK := (lKind == "image" && pKind == "motion") || (siteID == site.Douyin && lKind == "motion" && pKind == "image")
	if lKind != pKind && !livePhotoOK && lKind != "unknown" && pKind != "unknown" {
		return false
	}
	lID := library.NotePageMediaID(local, localIdx)
	pID := library.SanitizeMediaToken(pp.MediaID)
	remURLs := planPageRemoteURLs(pp)
	if lID != "" {
		return library.MediaIDsMatch(string(siteID), lID, pID, remURLs...)
	}
	if lSrc := localPageSourceKey(local, lp); lSrc != "" {
		for _, u := range pp.ImageURLs {
			if rSrc := bilibiliSourceKey(u); rSrc != "" && rSrc == lSrc {
				return true
			}
		}
		for _, u := range pp.VideoURLs {
			if rSrc := bilibiliSourceKey(u); rSrc != "" && rSrc == lSrc {
				return true
			}
		}
	}
	if library.IsMediaIDProtectedSite(string(siteID)) && pID != "" {
		return false
	}
	if lKind == "video" && lp.Duration > 0 && pp.DurationSec > 0 {
		return !durationChangedSubstantively(lp.Duration, pp.DurationSec)
	}
	return false
}

// isSafeXArticleUpgrade reports whether plan non-destructively upgrades an older
// X article post (direct, retweeted, or quoted) cached only as a degraded
// CardKindArticle / URL stub into a full offline ItemArticle (DEC-093 / DEC-096).
func isSafeXArticleUpgrade(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	if plan.Site != site.X || local.Article != nil || plan.Article == nil {
		return false
	}
	if local.Card != nil && strings.EqualFold(strings.TrimSpace(local.Card.Kind), "article") {
		return true
	}
	belowStd := local.CacheStandardVersion < library.XCacheStandardVersion
	if originHasArticleUpgradeSignal(local.Origin, belowStd, 0) {
		return true
	}
	if belowStd && (strings.EqualFold(strings.TrimSpace(local.DynamicType), "forward") ||
		strings.EqualFold(strings.TrimSpace(local.DynamicType), "DYNAMIC_TYPE_FORWARD")) {
		return true
	}
	return isDegradedXArticleStubText(extractLocalRootText(local))
}

func originHasArticleUpgradeSignal(orig *library.ItemOrigin, belowStd bool, depth int) bool {
	if orig == nil || depth > 4 {
		return false
	}
	if orig.Card != nil && strings.EqualFold(strings.TrimSpace(orig.Card.Kind), "article") {
		return true
	}
	if belowStd && (strings.TrimSpace(orig.ID) != "" || isDegradedXArticleStubText(orig.Text)) {
		return true
	}
	return originHasArticleUpgradeSignal(orig.Origin, belowStd, depth+1)
}

func isDegradedXArticleStubText(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return true
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return true
	}
	for _, f := range fields {
		lower := strings.ToLower(f)
		if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			return false
		}
	}
	return true
}

// findXThreadSubsequenceStart finds the contiguous slice in planThread that
// matches localThread (supporting both trailing self-replies and prepended
// ThreadAncestors, DEC-096).
func findXThreadSubsequenceStart(localThread []library.ItemThreadPart, planThread []PlannedThreadPart) (startIdx int, textMismatch bool, ok bool) {
	if len(localThread) == 0 || len(planThread) < len(localThread) {
		return -1, false, false
	}
	firstID := strings.TrimSpace(localThread[0].ID)
	maxStart := len(planThread) - len(localThread)
	tryAt := func(offset int) (bool, bool) {
		for i := range localThread {
			lID := strings.TrimSpace(localThread[i].ID)
			pID := strings.TrimSpace(planThread[offset+i].ID)
			if lID != "" && pID != "" && lID != pID {
				return false, false
			}
			lt := normalizeCompareText(localThread[i].Text)
			pt := normalizeCompareText(planThread[offset+i].Text)
			if lt != "" && pt != "" && lt != pt && !looksLikeTruncatedPrefix(lt, pt) && !looksLikeTruncatedPrefix(pt, lt) {
				return false, true
			}
		}
		return true, false
	}
	if firstID != "" {
		for offset := 0; offset <= maxStart; offset++ {
			if strings.TrimSpace(planThread[offset].ID) == firstID {
				matched, txtErr := tryAt(offset)
				return offset, txtErr, matched
			}
		}
		return -1, false, false
	}
	matched, txtErr := tryAt(0)
	if matched {
		return 0, false, true
	}
	return -1, txtErr, false
}

func isSafeXThreadAppend(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	return isSafeXThreadAppendDerived(withDerivedLocalMediaIDs(local), plan)
}

func isSafeXThreadAppendDerived(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	if plan.Site != site.X || len(plan.Thread) <= len(local.Thread) {
		return false
	}
	startIdx := 0
	if len(local.Thread) > 0 {
		idx, _, ok := findXThreadSubsequenceStart(local.Thread, plan.Thread)
		if !ok {
			return false
		}
		startIdx = idx
	}

	// Case 1: Single-video focal tweet expanding into a multi-page self-reply thread (DEC-096).
	localIsSingleVideo := len(local.NotePages) == 0 && local.DouyinVideo != nil && local.DouyinVideo.File != ""
	if localIsSingleVideo {
		if len(plan.Pages) < 2 {
			return false
		}
		lMediaID := library.SanitizeMediaToken(local.DouyinVideo.MediaID)
		if lMediaID == "" && len(local.AssetIDs) > 0 {
			lMediaID = library.SanitizeMediaToken(local.AssetIDs[0])
		}
		var candIndexes []int
		if len(local.Thread) > 0 {
			for i := 0; i < len(local.Thread); i++ {
				candIndexes = append(candIndexes, plan.Thread[startIdx+i].MediaIndexes...)
			}
		} else {
			for _, seg := range plan.Thread {
				if strings.TrimSpace(seg.ID) != "" && strings.TrimSpace(seg.ID) == strings.TrimSpace(local.RawID) {
					candIndexes = append(candIndexes, seg.MediaIndexes...)
					break
				}
			}
		}
		if len(candIndexes) == 0 {
			for i := range plan.Pages {
				candIndexes = append(candIndexes, i+1)
			}
		}
		for _, oneBased := range candIndexes {
			if oneBased < 1 || oneBased > len(plan.Pages) {
				continue
			}
			pp := plan.Pages[oneBased-1]
			pKind := normalizeComparablePageKind(site.X, pp.Kind, strings.EqualFold(pp.Kind, "gif") || strings.EqualFold(pp.Kind, "animated_gif"))
			if pKind != "video" && pKind != "video_gif" {
				continue
			}
			pID := library.SanitizeMediaToken(pp.MediaID)
			remURLs := planPageRemoteURLs(pp)
			if lMediaID != "" {
				if library.MediaIDsMatch(string(site.X), lMediaID, pID, remURLs...) {
					return true
				}
				continue
			}
			if pID != "" {
				continue
			}
			if !durationChangedSubstantively(local.Duration, pp.DurationSec) {
				return true
			}
		}
		return false
	}

	if len(plan.Pages) <= len(local.NotePages) {
		return false
	}

	// Case 2: Multi-page or text-only focal tweet gaining thread replies and/or prepended ThreadAncestors.
	// Align local.NotePages to plan.Pages via MediaIndexes when ThreadAncestors shifted indices.
	var alignedPlanPages []PlannedNotePage
	if len(local.NotePages) > 0 {
		var mappedIdx []int
		if len(local.Thread) > 0 {
			for i := 0; i < len(local.Thread); i++ {
				mappedIdx = append(mappedIdx, plan.Thread[startIdx+i].MediaIndexes...)
			}
		} else if rawID := strings.TrimSpace(local.RawID); rawID != "" {
			for _, seg := range plan.Thread {
				if strings.TrimSpace(seg.ID) == rawID {
					mappedIdx = append(mappedIdx, seg.MediaIndexes...)
					break
				}
			}
		}
		if len(mappedIdx) == len(local.NotePages) {
			valid := true
			for _, oneBased := range mappedIdx {
				if oneBased < 1 || oneBased > len(plan.Pages) {
					valid = false
					break
				}
				alignedPlanPages = append(alignedPlanPages, plan.Pages[oneBased-1])
			}
			if !valid {
				alignedPlanPages = nil
			}
		}
		if len(alignedPlanPages) != len(local.NotePages) {
			alignedPlanPages = plan.Pages[:len(local.NotePages)]
		}
	}

	for i := range local.NotePages {
		lp := local.NotePages[i]
		pp := alignedPlanPages[i]
		lID := library.NotePageMediaID(local, i)
		pID := library.SanitizeMediaToken(pp.MediaID)
		remURLs := planPageRemoteURLs(pp)
		if lID != "" && library.MediaIDsConflict(string(site.X), lID, pID, remURLs...) {
			return false
		}
		lKind := normalizeComparablePageKind(site.X, lp.Kind, lp.GIF)
		pKind := normalizeComparablePageKind(site.X, pp.Kind, strings.EqualFold(pp.Kind, "gif") || strings.EqualFold(pp.Kind, "animated_gif"))
		if lKind != pKind && !(lKind == "image" && pKind == "motion" && (lID == "" || pID == "" || library.MediaIDsMatch(string(site.X), lID, pID, remURLs...))) && lKind != "unknown" {
			return false
		}
	}
	return true
}

func pageKindMatchesForReuse(siteID site.ID, lp library.NotePageRecord, page PlannedNotePage) bool {
	lKind := normalizeComparablePageKind(siteID, lp.Kind, lp.GIF)
	pKind := normalizeComparablePageKind(siteID, page.Kind, strings.EqualFold(page.Kind, "gif") || strings.EqualFold(page.Kind, "animated_gif"))
	return lKind == pKind || (lKind == "image" && pKind == "motion") || lKind == "unknown"
}

func buildPlanPageSourceKeySet(page PlannedNotePage) map[string]bool {
	var keys map[string]bool
	add := func(raw string) {
		if k := bilibiliSourceKey(raw); k != "" {
			if keys == nil {
				keys = make(map[string]bool)
			}
			keys[k] = true
		}
	}
	for _, u := range page.ImageURLs {
		add(u)
	}
	for _, u := range page.VideoURLs {
		add(u)
	}
	return keys
}

// findReusableLocalPage looks up an unchanged verified page from localMeta whose
// MediaID, AssetIDs entry, stored Source URL, or single-video DouyinVideo record
// matches page (falling back to index matching only when page count did not
// expand/shift and no identity conflicts exist) so verified local files can be
// copied into stageDir without data loss or cross-slot misassignment.
func findReusableLocalPage(localMeta library.ItemMetadata, plan WorkDownloadPlan, page PlannedNotePage, pageIdx int, isConflictReplace bool) (library.NotePageRecord, bool) {
	lp, _, ok := findReusableLocalPageWithIndexDerived(withDerivedLocalMediaIDs(localMeta), plan, page, pageIdx, isConflictReplace, false)
	return lp, ok
}

func findReusableLocalPageWithIndexDerived(localMeta library.ItemMetadata, plan WorkDownloadPlan, page PlannedNotePage, pageIdx int, isConflictReplace, trustManifest bool) (library.NotePageRecord, int, bool) {
	pID := library.SanitizeMediaToken(page.MediaID)
	remURLs := planPageRemoteURLs(page)
	// 1. Site-aware MediaID match on NotePages (including offline-derived X/Weibo/Douyin tokens).
	if pID != "" || len(remURLs) > 0 {
		for i, lp := range localMeta.NotePages {
			lID := library.NotePageMediaID(localMeta, i)
			if lID != "" && library.MediaIDsMatch(string(plan.Site), lID, pID, remURLs...) {
				if library.SanitizeMediaToken(lp.MediaID) != "" || pageKindMatchesForReuse(plan.Site, lp, page) {
					return lp, i, true
				}
			}
		}
	}

	// 2. Exact sanitized Source URL match (for legacy lp.MediaID == "" or shifted superset pages).
	planURLKeys := buildPlanPageSourceKeySet(page)
	if len(planURLKeys) > 0 {
		for i, lp := range localMeta.NotePages {
			lID := library.NotePageMediaID(localMeta, i)
			if lID != "" && library.MediaIDsConflict(string(plan.Site), lID, pID, remURLs...) {
				continue
			}
			if !pageKindMatchesForReuse(plan.Site, lp, page) {
				continue
			}
			if lSrc := localPageSourceKey(localMeta, lp); lSrc != "" && planURLKeys[lSrc] {
				return lp, i, true
			}
		}
	}

	// 2.5. Unique duration match for legacy video pages lacking MediaID/AssetID/Source on expanded plans.
	if normalizeComparablePageKind(plan.Site, page.Kind, strings.EqualFold(page.Kind, "gif") || strings.EqualFold(page.Kind, "animated_gif")) == "video" && page.DurationSec > 0 &&
		!(library.IsMediaIDProtectedSite(string(plan.Site)) && pID != "") {
		var durMatch library.NotePageRecord
		durMatchIdx := -1
		durMatches := 0
		for i, lp := range localMeta.NotePages {
			if library.NotePageMediaID(localMeta, i) != "" || lp.Duration <= 0 || !pageKindMatchesForReuse(plan.Site, lp, page) {
				continue
			}
			if len(planURLKeys) > 0 {
				if lSrc := localPageSourceKey(localMeta, lp); lSrc != "" && !planURLKeys[lSrc] {
					continue
				}
			}
			if !durationChangedSubstantively(lp.Duration, page.DurationSec) {
				durMatch = lp
				durMatchIdx = i
				durMatches++
			}
		}
		if durMatches == 1 {
			return durMatch, durMatchIdx, true
		}
	}

	// 3. Single-video -> multi-page superset expansion: synthesize reusable video page from localMeta.DouyinVideo.
	if len(localMeta.NotePages) == 0 && localMeta.DouyinVideo != nil && localMeta.DouyinVideo.File != "" &&
		evalMediaIsValid(localMeta, localMeta.DouyinVideo.File, trustManifest) &&
		localSingleVideoMatchesPlanPage(localMeta, plan.Site, page) {
		dvCopy := *localMeta.DouyinVideo
		localCover := ""
		for _, mf := range localMeta.Media {
			if mf.Role == "cover" && evalMediaIsValid(localMeta, mf.Path, trustManifest) {
				localCover = mf.Path
				break
			}
		}
		return library.NotePageRecord{
			Index:     pageIdx,
			Kind:      "video",
			MediaID:   firstNonEmptyStr(library.SanitizeMediaToken(dvCopy.MediaID), pID),
			Cover:     localCover,
			Video:     dvCopy.File,
			Width:     dvCopy.Width,
			Height:    dvCopy.Height,
			Duration:  localMeta.Duration,
			VideoInfo: &dvCopy,
		}, -1, true
	}

	// 4. Legacy index fallback (lp.MediaID == "") ONLY when page count did not shift
	// and neither AssetIDs nor Source URL contradicts page identity.
	if !isConflictReplace && len(localMeta.NotePages) == len(plan.Pages) {
		for i, lp := range localMeta.NotePages {
			if lp.Index != pageIdx || library.NotePageMediaID(localMeta, i) != "" {
				continue
			}
			if len(planURLKeys) > 0 {
				if lSrc := localPageSourceKey(localMeta, lp); lSrc != "" && !planURLKeys[lSrc] {
					continue
				}
			}
			if !pageKindMatchesForReuse(plan.Site, lp, page) {
				continue
			}
			return lp, i, true
		}
	}
	return library.NotePageRecord{}, -1, false
}

// --- Text / Summary / Fingerprint Helpers for WorkDownloadPlan ---

func extractLocalRootText(local library.ItemMetadata) string {
	txt := strings.TrimSpace(library.EffectiveBodyText(local))
	if local.Site == string(site.X) && len(local.Thread) > 0 {
		for _, seg := range local.Thread {
			if seg.ID == local.RawID && strings.TrimSpace(seg.Text) != "" {
				return strings.TrimSpace(seg.Text)
			}
		}
		if strings.TrimSpace(local.Desc) != "" {
			return strings.TrimSpace(local.Desc)
		}
	}
	return txt
}

func extractPlanFocalText(plan WorkDownloadPlan, rawID string) string {
	if plan.Site == site.X && len(plan.Thread) > 0 {
		for _, seg := range plan.Thread {
			if strings.TrimSpace(seg.ID) == strings.TrimSpace(rawID) && strings.TrimSpace(seg.Text) != "" {
				return strings.TrimSpace(seg.Text)
			}
		}
	}
	if desc := strings.TrimSpace(plan.Desc); desc != "" {
		if library.IsSyntheticPlaceholderText(string(plan.Site), rawID, desc) {
			return ""
		}
		return desc
	}
	return ""
}

func extractPlanFocalShapeForFingerprint(plan WorkDownloadPlan, rawID string, planAssets []string) (remoteKind string, assets []string, pageCount int, singleVidDur int) {
	if plan.Site == site.X && len(plan.Thread) > 0 {
		for _, seg := range plan.Thread {
			if strings.TrimSpace(seg.ID) == strings.TrimSpace(rawID) {
				var focalPages []PlannedNotePage
				for _, idx := range seg.MediaIndexes {
					if idx >= 1 && idx <= len(plan.Pages) {
						focalPages = append(focalPages, plan.Pages[idx-1])
					}
				}
				for _, pg := range focalPages {
					if tok := library.SanitizeMediaToken(pg.MediaID); tok != "" {
						assets = append(assets, tok)
					}
				}
				if len(focalPages) == 1 && strings.EqualFold(focalPages[0].Kind, "video") {
					return "video", assets, 0, focalPages[0].DurationSec
				}
				return "dynamic", assets, len(focalPages), 0
			}
		}
	}
	planIsSingleVideo := len(plan.Pages) == 0 && (len(plan.VideoURLs) > 0 || len(plan.OriginalURLs) > 0 || plan.HLSOnly || strings.EqualFold(plan.Kind, "video"))
	if planIsSingleVideo {
		return "video", planAssets, 0, plan.DurationSec
	}
	return "dynamic", planAssets, len(plan.Pages), 0
}

func describeLocalWorkSummary(local library.ItemMetadata) string {
	if len(local.NotePages) > 0 {
		return fmt.Sprintf("已缓存 %d 项媒体（%s）", len(local.NotePages), firstNonEmptyStr(local.Title, local.Text, local.RawID))
	}
	if local.DouyinVideo != nil && local.DouyinVideo.File != "" {
		q := firstNonEmptyStr(local.DouyinVideo.QualityName, local.DouyinVideo.Gear, "视频")
		return fmt.Sprintf("已缓存视频 %s（%ds）", q, local.Duration)
	}
	return fmt.Sprintf("已缓存正文（%s）", firstNonEmptyStr(local.Title, local.Text, local.RawID))
}

func describeRemotePlanSummary(plan WorkDownloadPlan, diffDesc string) string {
	if len(plan.Pages) > 0 {
		return fmt.Sprintf("源站当前 %d 项媒体（%s）", len(plan.Pages), diffDesc)
	}
	if len(plan.VideoURLs) > 0 || len(plan.OriginalURLs) > 0 {
		q := firstNonEmptyStr(plan.QualityName, plan.VideoGear, "视频")
		return fmt.Sprintf("源站当前视频 %s（%s）", q, diffDesc)
	}
	return fmt.Sprintf("源站当前正文（%s）", diffDesc)
}
