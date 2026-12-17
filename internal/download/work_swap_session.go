package download

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
)

// workEnqueueSpec parameterizes the shared enqueue flow across WorkDownloadPlan
// sites (Douyin, X, Weibo) while delegating site-specific identity, placement,
// and display normalization to PrepareTask.
type workEnqueueSpec struct {
	Site                    site.ID
	AuthAction              string
	RawTarget               string
	Source                  string
	Plan                    *WorkDownloadPlan
	SitePlan                *site.DownloadPlan
	NoPlannerMessage        string
	FallbackDegradedItemKey func(rawTarget string) string
	PrepareTask             func(ctx context.Context, plan *WorkDownloadPlan, mode string, forceOverwrite bool, source string) (Task, error)
}

// workPlanFetchSpec parameterizes initial-plan consumption and fresh-plan
// fetching across Douyin, X, and Weibo executors.
type workPlanFetchSpec struct {
	Site             site.ID
	AuthAction       string
	TaskID           string
	TargetID         string
	Source           string
	NoPlannerMessage string
	HasUsableInitial func(WorkDownloadPlan) bool
	NormalizePlan    func(plan *WorkDownloadPlan, fetchedFresh bool)
}

func (m *Manager) workPlanOptions(source string) WorkPlanOptions {
	m.mu.Lock()
	opts := WorkPlanOptions{
		VideoQuality: m.dlSettings.VideoQuality,
		CodecOrder:   append([]string(nil), m.dlSettings.CodecOrder...),
		Source:       source,
	}
	m.mu.Unlock()
	return opts
}

func (m *Manager) enqueueWorkPlan(ctx context.Context, spec workEnqueueSpec) (Task, error) {
	authAction := strings.TrimSpace(spec.AuthAction)
	if authAction == "" {
		authAction = "download:" + string(spec.Site)
	}

	planner, hasPlanner := m.getWorkPlanner(spec.Site)
	if checker, ok := planner.(SiteAuthChecker); ok {
		if err := checker.RequireAuth(authAction); err != nil {
			return Task{}, err
		}
	}
	if m.isMigrationBlocked() {
		return Task{}, errCacheMigrationBlocked
	}

	source := strings.TrimSpace(spec.Source)
	if source == "" {
		source = "manual"
	}
	if source == "manual" {
		ctx = site.WithManualProbe(ctx)
	} else if (source == "auto" || source == "queue") && !site.IsManualProbe(ctx) && site.AutomaticRequestSource(ctx) == "" {
		ctx = site.WithAutomaticRequests(ctx, m.autoRequestSource())
	}

	var reqPlanMode string
	var reqPlanForce bool
	if spec.Plan != nil {
		reqPlanMode = spec.Plan.ConflictResolution
		reqPlanForce = spec.Plan.ForceOverwrite
	}
	mode := effectiveConflictResolution(ctx, reqPlanMode)
	forceOverwrite := effectiveForceOverwrite(ctx, source, reqPlanForce)

	var plan WorkDownloadPlan
	switch {
	case spec.Plan != nil:
		plan = *spec.Plan
	case spec.SitePlan != nil:
		plan = convertSiteDownloadPlan(*spec.SitePlan)
	default:
		if !hasPlanner {
			return Task{}, &site.Error{
				Site:    spec.Site,
				Kind:    site.ErrKindUnavailable,
				Message: spec.NoPlannerMessage,
			}
		}
		fetched, err := planner.PlanWorkDownload(ctx, spec.RawTarget, m.workPlanOptions(source))
		if err != nil {
			candKey := ""
			if spec.FallbackDegradedItemKey != nil {
				candKey = spec.FallbackDegradedItemKey(spec.RawTarget)
			}
			return Task{}, m.wrapDegradedIfLocalProtected(candKey, mode, err)
		}
		plan = fetched
	}

	plan.Site = spec.Site
	if strings.TrimSpace(plan.TargetID) == "" {
		plan.TargetID = spec.RawTarget
	}
	if mode != "" {
		plan.ConflictResolution = mode
	}
	plan.ForceOverwrite = forceOverwrite

	taskIn, err := spec.PrepareTask(ctx, &plan, mode, forceOverwrite, source)
	if err != nil {
		return Task{}, err
	}
	if taskIn.Site == "" {
		taskIn.Site = string(spec.Site)
	}
	if taskIn.Source == "" {
		taskIn.Source = source
	}
	if taskIn.Page <= 0 {
		taskIn.Page = 1
	}
	taskIn.ConflictResolution = mode
	taskIn.ForceOverwrite = forceOverwrite

	t, err := m.enqueueSingleTaskWithPlan(taskIn, &plan)
	if err != nil {
		return Task{}, err
	}
	if mode != "" {
		m.storeTaskResolutionAndPages(t.TaskID, mode, nil)
	}
	if forceOverwrite {
		m.storeTaskForceOverwrite(t.TaskID, true)
	}
	m.markManualProbeIfBackedOff(ctx, t.TaskID, t.Site)

	m.notifyWake()
	return t, nil
}

func defaultHasUsableInitialWorkPlan(p WorkDownloadPlan) bool {
	return p.TargetID != "" ||
		p.AuthorUID != "" ||
		len(p.VideoURLs) > 0 ||
		len(p.AudioURLs) > 0 ||
		len(p.OriginalURLs) > 0 ||
		len(p.Pages) > 0 ||
		p.Article != nil
}

func (m *Manager) consumeOrFetchWorkPlan(ctx context.Context, spec workPlanFetchSpec) (WorkDownloadPlan, WorkPlanner, error) {
	authAction := strings.TrimSpace(spec.AuthAction)
	if authAction == "" {
		authAction = "download:" + string(spec.Site)
	}

	m.mu.Lock()
	initial, hasInitial := m.initialPlans[spec.TaskID]
	if hasInitial {
		delete(m.initialPlans, spec.TaskID)
	}
	planner := m.planners[spec.Site]
	opts := WorkPlanOptions{
		VideoQuality: m.dlSettings.VideoQuality,
		CodecOrder:   append([]string(nil), m.dlSettings.CodecOrder...),
		Source:       spec.Source,
	}
	m.mu.Unlock()

	usableFn := spec.HasUsableInitial
	if usableFn == nil {
		usableFn = defaultHasUsableInitialWorkPlan
	}
	if hasInitial && usableFn(initial) {
		if spec.NormalizePlan != nil {
			spec.NormalizePlan(&initial, false)
		}
		return initial, planner, nil
	}
	if planner == nil {
		return WorkDownloadPlan{}, nil, &site.Error{
			Site:    spec.Site,
			Kind:    site.ErrKindUnavailable,
			Message: spec.NoPlannerMessage,
		}
	}
	if checker, ok := planner.(SiteAuthChecker); ok {
		if err := checker.RequireAuth(authAction); err != nil {
			return WorkDownloadPlan{}, planner, err
		}
	}
	plan, err := planner.PlanWorkDownload(ctx, spec.TargetID, opts)
	if err != nil {
		return WorkDownloadPlan{}, planner, err
	}
	if hasInitial && initial.ConflictResolution != "" && plan.ConflictResolution == "" {
		plan.ConflictResolution = initial.ConflictResolution
	}
	if hasInitial && initial.ForceOverwrite {
		plan.ForceOverwrite = true
	}
	plan.Site = spec.Site
	if spec.NormalizePlan != nil {
		spec.NormalizePlan(&plan, true)
	}
	return plan, planner, nil
}

// prepareWorkTaskPlan runs the common task-start plan consumption and
// ConflictResolution / ForceOverwrite reconciliation shared across site workers.
func (m *Manager) prepareWorkTaskPlan(
	ctx context.Context,
	t *Task,
	spec workPlanFetchSpec,
	fallbackDegradedItemKey string,
) (context.Context, WorkDownloadPlan, WorkPlanner, error) {
	storedMode, _ := m.taskResolutionAndPages(t.TaskID)
	mode := effectiveConflictResolution(ctx, t.ConflictResolution, storedMode)

	plan, planner, err := m.consumeOrFetchWorkPlan(ctx, spec)
	if err != nil {
		return ctx, WorkDownloadPlan{}, nil, m.wrapDegradedIfLocalProtected(fallbackDegradedItemKey, mode, err)
	}
	mode = effectiveConflictResolution(ctx, t.ConflictResolution, storedMode, plan.ConflictResolution)
	plan.ConflictResolution = mode
	t.ConflictResolution = mode

	forceOverwrite := effectiveForceOverwrite(ctx, t.Source, t.ForceOverwrite, m.taskForceOverwrite(t.TaskID), plan.ForceOverwrite)
	plan.ForceOverwrite = forceOverwrite
	t.ForceOverwrite = forceOverwrite
	if forceOverwrite {
		ctx = WithForceOverwrite(ctx)
	}
	return ctx, plan, planner, nil
}

// resolveWorkItemDir loads any existing item for itemKey (recovering an
// interrupted swap if present), preserves an existing item's directory in place,
// ensures defaultDir / t.ItemDir stays within CacheDir, creates the directory,
// and stamps t.ItemKey and t.ItemDir.
func (m *Manager) resolveWorkItemDir(t *Task, itemKey, defaultDir string) (library.ItemMetadata, bool, string, error) {
	previous, exists, err := m.fetchExistingAnyKind(itemKey)
	if err != nil {
		return library.ItemMetadata{}, false, "", err
	}
	if exists && previous.ItemDir != "" {
		_, _ = m.recoverItemSwapLocked(previous.ItemDir, previous)
		previous, exists, err = m.fetchExistingAnyKind(itemKey)
		if err != nil {
			return library.ItemMetadata{}, false, "", err
		}
	}
	cacheRoot := m.lib.CacheDir()
	itemDir, err := library.EnsureWithinRoot(cacheRoot, defaultDir)
	if err != nil {
		return library.ItemMetadata{}, false, "", err
	}
	if exists && previous.ItemDir != "" {
		itemDir = previous.ItemDir
	} else if t != nil && t.ItemDir != "" {
		if checked, cErr := library.EnsureWithinRoot(cacheRoot, t.ItemDir); cErr == nil {
			itemDir = checked
		}
	}
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		return library.ItemMetadata{}, false, "", err
	}
	if t != nil {
		t.ItemKey = itemKey
		t.ItemDir = itemDir
	}
	return previous, exists, itemDir, nil
}

// resolveWorkItemDirWithForward wraps resolveWorkItemDir for sites with
// forwards/ attribution (X, Weibo), preserving an already-cached item's
// directory, forward classification, and via metadata in place.
func (m *Manager) resolveWorkItemDirWithForward(
	t *Task,
	itemKey, defaultDir string,
	forward bool,
	via *library.ItemVia,
) (library.ItemMetadata, bool, string, bool, *library.ItemVia, error) {
	previous, exists, itemDir, err := m.resolveWorkItemDir(t, itemKey, defaultDir)
	if err != nil {
		return library.ItemMetadata{}, false, "", false, nil, err
	}
	resolvedForward := forward
	resolvedVia := via
	if exists && previous.ItemDir != "" {
		if previous.Via != nil {
			cp := *previous.Via
			resolvedVia = &cp
		} else {
			resolvedVia = nil
		}
		resolvedForward = (resolvedVia != nil && resolvedVia.Reason == library.ViaForward) ||
			strings.EqualFold(strings.TrimSpace(previous.DynamicType), "forward")
	}
	return previous, exists, itemDir, resolvedForward, resolvedVia, nil
}

// preserveExistingWorkDirAndVia keeps an already-cached item's directory and
// via attribution unchanged during enqueue so existing items never move folders.
func (m *Manager) preserveExistingWorkDirAndVia(itemKey, defaultDir string, via *library.ItemVia) (string, *library.ItemVia) {
	if existing, exists, gErr := m.fetchExistingAnyKind(itemKey); gErr == nil && exists && existing.ItemDir != "" {
		if existing.Via != nil {
			cp := *existing.Via
			return existing.ItemDir, &cp
		}
		return existing.ItemDir, nil
	}
	return defaultDir, via
}

// workSwapSessionConfig configures a workSwapSession lifecycle transaction.
type workSwapSessionConfig struct {
	Task     *Task
	Plan     WorkDownloadPlan
	Previous library.ItemMetadata
	Exists   bool
	ItemDir  string
	ItemKey  string
	RawID    string

	// SkipPreCheck optionally returns true to bypass EvaluateWorkPlan when a
	// site-specific monotonic preservation rule takes precedence (e.g. X/Weibo
	// forwarded/quoted posts whose remote Origin became unavailable while local
	// V1 holds a valid Origin snapshot).
	SkipPreCheck func(previous library.ItemMetadata, plan WorkDownloadPlan, mode string, forceOverwrite bool) bool
}

// workPageSlot captures the resolved local-reuse and pure-deletion mapping for
// one PlannedNotePage inside a workSwapSession.
type workPageSlot struct {
	RemotePageIdx       int
	PageIdx             int
	Prefix              string
	ReusableLocal       library.NotePageRecord
	CanReuseLocal       bool
	CleanMediaID        string
	UnverifiedLocalSlot bool
}

// workImageSlotRequest describes one cover or page image slot processed by
// workSwapSession.StageOrUpgradeImageSlot / StageOrUpgradeImageSlotDetailed.
type workImageSlotRequest struct {
	Site            site.ID
	Role            string
	DstStem         string
	CanReuseLocal   bool
	AllowUpgrade    bool
	LocalRel        string
	LocalW          int
	LocalH          int
	CandidateURLs   []string
	PlannedW        int
	PlannedH        int
	IsGIFSlot       bool
	Transport       site.MediaTransportSpec
	RefreshURLs     func() ([]string, error)
	UpgradeOpts     ImageSlotUpgradeOptions
	DecodeLocalDims bool

	// Optional site-specific hooks; nil falls back to cacheSniffedImageWithUpgradeOpts
	// and ShouldUpgradeLocalImageSlot respectively.
	FetchImage    func(ctx context.Context, t *Task, dir string, prev library.ItemMetadata, exists bool) (*library.MediaFile, error)
	ShouldUpgrade func(localFull string, localMF library.MediaFile, effLocalW, effLocalH int) bool
}

// workImageSlotResult reports the staged/reused media together with whether a
// fresh remote fetch was attempted and whether it fell back to local V1 on error.
type workImageSlotResult struct {
	Media        *library.MediaFile
	FetchedFresh bool
	FetchFailed  bool
}

// workSwapSession is an RAII transaction helper owning the common protected-swap
// lifecycle for WorkDownloadPlan executors:
//   - Offline media-ID derivation and authoritative EvaluateWorkPlan pre-check,
//   - Protected .trace-stage-* directory creation, active-stage tracking, subtask
//     cloning/syncing, and guaranteed cleanup on exit,
//   - Pure-deletion slot mapping and unmatched local page preservation,
//   - Monotonic text/origin/link preservation and preserveUserRecheckDecisions,
//   - Partial-failure SaveItem fallback (for unprotected caches) vs atomic
//     commitStagedItemSwap / SaveItem on Commit.
type workSwapSession struct {
	mgr               *Manager
	task              *Task
	plan              WorkDownloadPlan
	cfg               settings.DownloadSettings
	previous          library.ItemMetadata
	exists            bool
	hasProtectedLocal bool
	itemDir           string
	itemKey           string
	rawID             string
	mode              string
	forceOverwrite    bool
	isConflict        bool
	skippedPreCheck   bool
	report            WorkDiffReport

	workDir      string
	workTask     *Task
	stageSub     Task
	untrackStage func()
	stageCapture *conflictStageCapture

	isPureDeletion     bool
	pureDelLocalIdxs   []int
	matchedLocalIdxSet map[int]bool

	partialMetaBuilder func(runErr error) library.ItemMetadata
	finalSaved         bool
	closed             bool
}

func (m *Manager) beginWorkSwapSession(ctx context.Context, cfg workSwapSessionConfig) (*workSwapSession, error) {
	m.mu.Lock()
	dlCfg := m.dlSettings
	m.mu.Unlock()

	previous := cfg.Previous
	if cfg.Exists {
		previous = withDerivedLocalMediaIDs(previous)
	}

	hasProtectedLocal := cfg.Exists && localHasProtectedContent(previous)

	var taskMode, taskSource string
	var taskForce bool
	if cfg.Task != nil {
		taskMode = cfg.Task.ConflictResolution
		taskSource = cfg.Task.Source
		taskForce = cfg.Task.ForceOverwrite
	}
	stageCapture := conflictStageCaptureFromContext(ctx)
	mode := effectiveConflictResolution(ctx, taskMode, cfg.Plan.ConflictResolution)
	forceOverwrite := effectiveForceOverwrite(ctx, taskSource, taskForce, cfg.Plan.ForceOverwrite)
	if stageCapture != nil {
		forceOverwrite = false
		if mode == "" {
			mode = ConflictResolveKeepBoth
		}
	}

	rawID := firstNonEmptyStr(strings.TrimSpace(cfg.RawID), strings.TrimSpace(cfg.Plan.TargetID), strings.TrimSpace(previous.RawID))
	if rawID == "" && cfg.Task != nil {
		rawID = strings.TrimSpace(cfg.Task.TargetID)
	}
	itemKey := firstNonEmptyStr(strings.TrimSpace(cfg.ItemKey), strings.TrimSpace(cfg.Plan.ItemKey), strings.TrimSpace(previous.ItemKey))
	if itemKey == "" && cfg.Task != nil {
		itemKey = strings.TrimSpace(cfg.Task.ItemKey)
	}

	var report WorkDiffReport
	isConflict := false
	skippedPreCheck := false
	if hasProtectedLocal {
		if cfg.SkipPreCheck != nil && cfg.SkipPreCheck(previous, cfg.Plan, mode, forceOverwrite) {
			skippedPreCheck = true
			report = WorkDiffReport{
				Verdict:        WorkVerdictNoOp,
				ProtectedLocal: true,
			}
		} else {
			report = EvaluateWorkPlan(previous, cfg.Plan, WorkEvalOptions{
				ItemKey:            itemKey,
				RawID:              rawID,
				Origin:             conflictOriginFromTask(cfg.Task),
				ConflictResolution: mode,
				ForceOverwrite:     forceOverwrite,
				DownloadSettings:   dlCfg,
				Now:                m.nowUTC(),
			})
			switch report.Verdict {
			case WorkVerdictDegraded:
				return nil, report.DegradedError()
			case WorkVerdictConflict:
				if report.Conflict != nil {
					isConflict = true
					if stageCapture == nil && !forceOverwrite && mode != ConflictResolveKeepBoth && mode != ConflictResolveUseRemote {
						notice := *report.Conflict
						planCopy := cfg.Plan
						notice.PrefetchedWorkPlan = &planCopy
						m.emitConflict(notice)
						return nil, ErrConflictDetected
					}
				}
			case WorkVerdictNoOp, WorkVerdictTier0MetaOnly, WorkVerdictSafeUpgrade, WorkVerdictSafeSuperset, WorkVerdictSafePureDeletion:
				// Authorized non-blocking verdicts continue into the protected swap session.
			}
			if stageCapture != nil {
				isConflict = true
			}
			if forceOverwrite && mode == "" {
				mode = ConflictResolveUseRemote
			}
		}
	} else {
		report = WorkDiffReport{
			Verdict:        WorkVerdictSafeUpgrade,
			ProtectedLocal: false,
		}
	}

	sess := &workSwapSession{
		mgr:               m,
		task:              cfg.Task,
		plan:              cfg.Plan,
		cfg:               dlCfg,
		previous:          previous,
		exists:            cfg.Exists,
		hasProtectedLocal: hasProtectedLocal,
		itemDir:           cfg.ItemDir,
		itemKey:           itemKey,
		rawID:             rawID,
		mode:              mode,
		forceOverwrite:    forceOverwrite,
		isConflict:        isConflict,
		skippedPreCheck:   skippedPreCheck,
		report:            report,
		workDir:           cfg.ItemDir,
		workTask:          cfg.Task,
		stageCapture:      stageCapture,
	}

	if stageCapture != nil {
		sess.isConflict = true
		sess.hasProtectedLocal = cfg.Exists && localHasProtectedContent(previous)
		sess.workDir = stageCapture.stageDir
		sess.stageSub = cloneStageSubtask(cfg.Task, stageCapture.stageDir)
		sess.workTask = &sess.stageSub
	} else if hasProtectedLocal {
		stageDir := filepath.Join(cfg.ItemDir, library.SwapStageDirPrefix+newSwapToken())
		if err := os.MkdirAll(stageDir, 0o700); err != nil {
			return nil, err
		}
		sess.workDir = stageDir
		sess.untrackStage = m.trackActiveStageDir(stageDir)
		sess.stageSub = cloneStageSubtask(cfg.Task, stageDir)
		sess.workTask = &sess.stageSub
	}

	if sess.IsAutoPreserve() {
		if report.IsPureDeletion && len(report.PureDeletionMatches) > 0 {
			sess.isPureDeletion = true
			sess.pureDelLocalIdxs = append([]int(nil), report.PureDeletionMatches...)
		} else if skippedPreCheck {
			if idxs, ok := matchWorkPlanPureDeletion(previous, cfg.Plan); ok {
				sess.isPureDeletion = true
				sess.pureDelLocalIdxs = idxs
			}
		}
		if sess.isPureDeletion {
			sess.matchedLocalIdxSet = make(map[int]bool, len(sess.pureDelLocalIdxs))
			for _, li := range sess.pureDelLocalIdxs {
				sess.matchedLocalIdxSet[li] = true
			}
		}
	}

	return sess, nil
}

func (s *workSwapSession) Settings() settings.DownloadSettings { return s.cfg }
func (s *workSwapSession) Previous() library.ItemMetadata      { return s.previous }
func (s *workSwapSession) Exists() bool                        { return s.exists }
func (s *workSwapSession) ExistsUnprotected() bool             { return s.exists && !s.hasProtectedLocal }
func (s *workSwapSession) HasProtectedLocal() bool             { return s.hasProtectedLocal }
func (s *workSwapSession) ItemDir() string                     { return s.itemDir }
func (s *workSwapSession) WorkDir() string                     { return s.workDir }
func (s *workSwapSession) WorkTask() *Task                     { return s.workTask }
func (s *workSwapSession) Mode() string                        { return s.mode }
func (s *workSwapSession) ForceOverwrite() bool                { return s.forceOverwrite }
func (s *workSwapSession) IsConflict() bool                    { return s.isConflict }
func (s *workSwapSession) SkippedPreCheck() bool               { return s.skippedPreCheck }
func (s *workSwapSession) Report() WorkDiffReport              { return s.report }
func (s *workSwapSession) Verdict() WorkDiffVerdict            { return s.report.Verdict }
func (s *workSwapSession) IsPureDeletion() bool                { return s.isPureDeletion }
func (s *workSwapSession) IsStageOnly() bool                   { return s.stageCapture != nil }

// RecordStageDegraded marks the active conflict stage snapshot as degraded
// (while allowing remaining valid V2 media to finish staging so keep_both can
// still succeed offline if >= 1 valid primary media remains, while use_remote is
// refused).
func (s *workSwapSession) RecordStageDegraded(reason string) {
	if s == nil || s.stageCapture == nil {
		return
	}
	s.stageCapture.degraded = true
	if s.stageCapture.degradedMsg == "" && strings.TrimSpace(reason) != "" {
		s.stageCapture.degradedMsg = sanitizeConflictText(reason, 200)
	}
}

// HandleProtectedSlotFailure evaluates a failed media slot against DEC-108's
// non-regression and conflict-staging rules. It returns:
//   - degradedErr != nil: caller MUST abort immediately with ErrRemoteDegradedRefused;
//   - recordDegradedPartial == true: slot is a genuine degradation/failure (add to
//     degradedPartialErrors); false means an unchanged-ID slot that was already
//     missing or a legacy placeholder in V1 (0 valid -> 0 valid, zero regression),
//     so caller records MissingRecord without failing the whole conflict swap.
func (s *workSwapSession) HandleProtectedSlotFailure(hasValidLocalSlot, canReuseLocal bool, err error, reason string) (degradedErr error, recordDegradedPartial bool) {
	if !s.hasProtectedLocal {
		return nil, false
	}
	if s.forceOverwrite {
		if isDegradedSiteError(err) {
			return wrapRemoteDegraded(err), true
		}
		return nil, true
	}
	if s.isConflict {
		// DEC-108 non-regression guard: an unchanged-ID slot that was ALREADY
		// missing or a legacy placeholder in V1 is zero regression (0 -> 0).
		if canReuseLocal && !hasValidLocalSlot {
			return nil, false
		}
		if s.stageCapture != nil {
			s.RecordStageDegraded(firstNonEmptyStr(reason, errorString(err)))
			return nil, true
		}
		if isDegradedSiteError(err) {
			return wrapRemoteDegraded(err), true
		}
		return nil, true
	}
	if hasValidLocalSlot && isWeiboPlaceholderError(err) && isDegradedSiteError(err) {
		return wrapRemoteDegraded(err), true
	}
	return nil, false
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ShouldPreserveMonotonic reports whether non-destructive monotonic text,
// origin, and media preservation applies (protected local cache without an
// active conflict replacement or manual force-overwrite).
func (s *workSwapSession) ShouldPreserveMonotonic() bool {
	return s.hasProtectedLocal && !s.isConflict && !s.forceOverwrite
}

// IsAutoPreserve reports whether automatic non-conflict preservation applies
// (no explicit conflict mode and no manual force-overwrite on a protected item).
func (s *workSwapSession) IsAutoPreserve() bool {
	return s.hasProtectedLocal && !s.isConflict && !s.forceOverwrite && s.mode == ""
}

// AllowPreservePreviousImages reports whether preserveValidPreviousImagesForStage
// may carry forward valid previous images into the committed item.
func (s *workSwapSession) AllowPreservePreviousImages() bool {
	return s.exists && !s.isConflict && !s.forceOverwrite && s.mode == ""
}

// PreserveText monotonically preserves localText over remoteText when
// ShouldPreserveMonotonic holds.
func (s *workSwapSession) PreserveText(localText, remoteText string, editAdvanced bool) string {
	if !s.ShouldPreserveMonotonic() {
		return remoteText
	}
	return preserveMonotonicText(localText, remoteText, editAdvanced)
}

// PreserveTextStripPlaceholder strips any legacy synthetic placeholder text from
// localText before applying monotonic preservation.
func (s *workSwapSession) PreserveTextStripPlaceholder(siteStr, rawID, localText, remoteText string, editAdvanced bool) string {
	if !s.ShouldPreserveMonotonic() {
		return remoteText
	}
	if library.IsSyntheticPlaceholderText(siteStr, rawID, localText) {
		localText = ""
	}
	return preserveMonotonicText(localText, remoteText, editAdvanced)
}

// PreserveBodyText monotonically preserves library.EffectiveBodyText(Previous)
// over remoteText when ShouldPreserveMonotonic holds.
func (s *workSwapSession) PreserveBodyText(remoteText string, editAdvanced bool) string {
	if !s.ShouldPreserveMonotonic() {
		return remoteText
	}
	return preserveMonotonicText(library.EffectiveBodyText(s.previous), remoteText, editAdvanced)
}

// PreserveOrigin applies preserveValidOriginSnapshot against Previous.Origin
// using the session's conflict and force-overwrite flags.
func (s *workSwapSession) PreserveOrigin(candidate *library.ItemOrigin, depth int) (*library.ItemOrigin, bool) {
	return preserveValidOriginSnapshot(candidate, s.previous.Origin, s.isConflict, s.forceOverwrite, depth)
}

// PreviousLinks returns Previous.Links when existing non-conflict links should
// be preserved, or nil on fresh items, conflict replacements, and force overwrites.
func (s *workSwapSession) PreviousLinks() []library.ItemLink {
	if s.exists && !s.isConflict && !s.forceOverwrite {
		return s.previous.Links
	}
	return nil
}

// ResolvePageSlot resolves the target 1-based page slot index (honoring DEC-102
// pure-deletion slot pinning), reusable local NotePageRecord, sanitized MediaID,
// and missing-MediaID guard for one PlannedNotePage.
func (s *workSwapSession) ResolvePageSlot(sliceIdx int, page PlannedNotePage) workPageSlot {
	remotePageIdx := page.Index
	if remotePageIdx <= 0 {
		remotePageIdx = sliceIdx + 1
	}
	pageIdx := remotePageIdx
	if s.isPureDeletion && sliceIdx < len(s.pureDelLocalIdxs) {
		localIdx := s.pureDelLocalIdxs[sliceIdx]
		if localIdx >= 0 && localIdx < len(s.previous.NotePages) {
			if lpIdx := s.previous.NotePages[localIdx].Index; lpIdx > 0 {
				pageIdx = lpIdx
			} else {
				pageIdx = localIdx + 1
			}
		}
	}
	reusableLP, canReuseLocal := findReusableLocalPage(s.previous, s.plan, page, pageIdx, s.isConflict)
	if s.forceOverwrite {
		canReuseLocal = false
	}
	cleanPageMediaID := firstNonEmptyStr(library.SanitizeMediaToken(page.MediaID), library.SanitizeMediaToken(reusableLP.MediaID))
	unverifiedLocalSlot := s.IsAutoPreserve() && canReuseLocal && library.SanitizeMediaToken(reusableLP.MediaID) == ""
	return workPageSlot{
		RemotePageIdx:       remotePageIdx,
		PageIdx:             pageIdx,
		Prefix:              fmt.Sprintf("images/%02d", pageIdx),
		ReusableLocal:       reusableLP,
		CanReuseLocal:       canReuseLocal,
		CleanMediaID:        cleanPageMediaID,
		UnverifiedLocalSlot: unverifiedLocalSlot,
	}
}

// FinalizeNotePages preserves unmatched author-deleted local pages (DEC-102)
// and any remaining valid previous images into workDir before Commit.
// prevOverride optionally supplies a filtered copy of Previous (e.g. X Article
// relocated asset exclusions) for preserveValidPreviousImagesForStage.
func (s *workSwapSession) FinalizeNotePages(
	mediaFiles []library.MediaFile,
	notePages []library.NotePageRecord,
	prevOverride *library.ItemMetadata,
) ([]library.MediaFile, []library.NotePageRecord) {
	if s.isPureDeletion {
		mediaFiles, notePages = preserveUnmatchedLocalPagesForPureDeletion(
			s.itemDir, s.workDir, s.previous, s.matchedLocalIdxSet, mediaFiles, notePages,
		)
	}
	prevForPreserve := s.previous
	if prevOverride != nil {
		prevForPreserve = *prevOverride
	}
	return preserveValidPreviousImagesForStage(
		s.itemDir, s.workDir, prevForPreserve, s.AllowPreservePreviousImages(), mediaFiles, notePages,
	)
}

// CheckProtectedPartialErrors enforces Invariant #2 on explicit conflict
// replacement and manual force-overwrite runs: any genuine partial media failure
// aborts direct swaps with ErrRemoteDegradedRefused so local V1 stays intact,
// or marks stage-only conflict snapshots as StageDegraded so keep_both remains
// possible while use_remote is refused (DEC-108).
func (s *workSwapSession) CheckProtectedPartialErrors(partialErrors []string, msgPrefix string) error {
	if len(partialErrors) == 0 {
		return nil
	}
	if s.stageCapture != nil {
		s.RecordStageDegraded(strings.Join(partialErrors, "; "))
		return nil
	}
	if s.hasProtectedLocal && (s.isConflict || s.forceOverwrite) {
		return wrapRemoteDegradedMsg(fmt.Sprintf("%s (%s)", msgPrefix, strings.Join(partialErrors, "; ")))
	}
	return nil
}

// StageOrUpgradeImageSlot reuses a verified local cover/page image when no
// upgrade applies, or safely upgrades it via ShouldUpgradeLocalImageSlot and
// VerifyUpgradedImageNotDowngradedForSite (falling back to the verified or
// locally-modified local file on downgrade or non-stop network error).
func (s *workSwapSession) StageOrUpgradeImageSlot(ctx context.Context, req workImageSlotRequest) (*library.MediaFile, error) {
	res, err := s.StageOrUpgradeImageSlotDetailed(ctx, req)
	return res.Media, err
}

// StageOrUpgradeImageSlotDetailed executes the guarded image-slot staging or
// upgrade lifecycle and additionally reports whether a fresh fetch occurred and
// whether a failed fetch fell back to local V1 (used by Weibo checked-ceiling
// state convergence).
func (s *workSwapSession) StageOrUpgradeImageSlotDetailed(ctx context.Context, req workImageSlotRequest) (workImageSlotResult, error) {
	fetchImage := req.FetchImage
	if fetchImage == nil {
		fetchImage = func(fctx context.Context, t *Task, dir string, prev library.ItemMetadata, exists bool) (*library.MediaFile, error) {
			return s.mgr.cacheSniffedImageWithUpgradeOpts(
				fctx, t, dir, prev, exists,
				req.Role, req.DstStem, req.CandidateURLs, req.PlannedW, req.PlannedH,
				req.Transport, req.RefreshURLs, req.UpgradeOpts,
			)
		}
	}
	if !s.hasProtectedLocal {
		imgMedia, imgErr := fetchImage(ctx, s.workTask, s.workDir, s.previous, s.exists)
		return workImageSlotResult{Media: imgMedia, FetchedFresh: true, FetchFailed: imgErr != nil}, imgErr
	}

	siteID := req.Site
	if siteID == "" {
		siteID = s.plan.Site
	}
	copyLocal := func(allowModified bool) (*library.MediaFile, error) {
		var copied *library.MediaFile
		var err error
		if allowModified {
			copied, err = copyLocalMediaToStageAllowModified(s.previous, req.LocalRel, req.DstStem, req.Role, s.workDir)
		} else {
			copied, err = copyLocalMediaToStageAs(s.previous, req.LocalRel, req.DstStem, req.Role, s.workDir)
		}
		if err != nil {
			return nil, err
		}
		if req.DecodeLocalDims {
			if srcFull, rErr := library.ResolveItemPath(s.previous.ItemDir, req.LocalRel); rErr == nil {
				if dw, dh, ok := DecodeImageDimensions(srcFull); ok {
					copied.Width = dw
					copied.Height = dh
				}
			}
		}
		return copied, nil
	}

	hasValidLocal := req.CanReuseLocal && req.LocalRel != "" && mediaIsValid(s.previous, req.LocalRel)
	if !s.forceOverwrite && hasValidLocal {
		localMF, _ := findMediaFileByPath(s.previous.Media, req.LocalRel)
		localFull, _ := library.ResolveItemPath(s.previous.ItemDir, req.LocalRel)
		effLocalW := firstPositiveInt(localMF.Width, req.LocalW)
		effLocalH := firstPositiveInt(localMF.Height, req.LocalH)
		shouldUpgrade := false
		if req.AllowUpgrade {
			if req.ShouldUpgrade != nil {
				shouldUpgrade = req.ShouldUpgrade(localFull, localMF, effLocalW, effLocalH)
			} else {
				shouldUpgrade = ShouldUpgradeLocalImageSlot(
					localFull,
					req.LocalRel,
					localMF.Source,
					effLocalW,
					effLocalH,
					req.CandidateURLs,
					req.PlannedW,
					req.PlannedH,
					req.UpgradeOpts,
				)
			}
		}
		if !shouldUpgrade {
			if copied, rErr := copyLocal(false); rErr == nil {
				s.mgr.setFileProgress(s.workTask, req.Role, copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
				return workImageSlotResult{Media: copied}, nil
			}
		} else {
			imgMedia, imgErr := fetchImage(ctx, s.workTask, s.workDir, s.previous, false)
			if imgErr == nil && imgMedia != nil {
				firstURL := ""
				if len(req.CandidateURLs) > 0 {
					firstURL = req.CandidateURLs[0]
				}
				newStagedFull, sErr := stagedFullPath(s.workDir, imgMedia.Path)
				if sErr == nil {
					if _, sz, sha, newW, newH, ok := VerifyUpgradedImageNotDowngradedForSite(
						siteID,
						localFull, effLocalW, effLocalH,
						newStagedFull, firstNonEmptyStr(imgMedia.Source, firstURL),
						req.PlannedW, req.PlannedH, req.IsGIFSlot,
					); ok {
						imgMedia.Bytes = sz
						imgMedia.SHA256 = sha
						if newW > 0 {
							imgMedia.Width = newW
						}
						if newH > 0 {
							imgMedia.Height = newH
						}
						return workImageSlotResult{Media: imgMedia, FetchedFresh: true}, nil
					}
					_ = os.Remove(newStagedFull)
				}
				copied, rErr := copyLocal(false)
				if rErr == nil {
					s.mgr.setFileProgress(s.workTask, req.Role, copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
					return workImageSlotResult{Media: copied, FetchedFresh: true}, nil
				}
				return workImageSlotResult{FetchedFresh: true}, rErr
			}
			if imgErr != nil && (isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil) {
				return workImageSlotResult{FetchedFresh: true, FetchFailed: true}, imgErr
			}
			if copied, rErr := copyLocal(false); rErr == nil {
				s.mgr.setFileProgress(s.workTask, req.Role, copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
				return workImageSlotResult{Media: copied, FetchedFresh: true, FetchFailed: true}, nil
			}
			if imgErr != nil {
				return workImageSlotResult{FetchedFresh: true, FetchFailed: true}, imgErr
			}
		}
	}

	imgMedia, imgErr := fetchImage(ctx, s.workTask, s.workDir, s.previous, false)
	if imgErr != nil && !s.forceOverwrite && req.CanReuseLocal && req.LocalRel != "" &&
		mediaIsValidOrLocallyModified(s.previous, req.LocalRel) &&
		ctx.Err() == nil && !isStorageError(imgErr) && !isSiteStopError(imgErr) {
		if copied, rErr := copyLocal(true); rErr == nil {
			s.mgr.setFileProgress(s.workTask, req.Role, copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
			return workImageSlotResult{Media: copied, FetchedFresh: true, FetchFailed: true}, nil
		}
	}
	return workImageSlotResult{Media: imgMedia, FetchedFresh: true, FetchFailed: imgErr != nil}, imgErr
}

// SetPartialMetaBuilder registers the partial-failure manifest builder invoked
// by Close when an unprotected cache fails before Commit.
func (s *workSwapSession) SetPartialMetaBuilder(fn func(runErr error) library.ItemMetadata) {
	s.partialMetaBuilder = fn
}

// Commit preserves user recheck decisions and commits meta either atomically via
// commitStagedItemSwap (for protected caches), into the conflict stage capture
// (for stageOnly mode), or directly via lib.SaveItem.
func (s *workSwapSession) Commit(meta library.ItemMetadata, relocatedV1Rels ...map[string]bool) error {
	preserveUserRecheckDecisions(&meta, s.previous, s.exists, s.mode)
	if s.stageCapture != nil {
		if s.hasProtectedLocal && localHasValidMedia(s.previous) && !stagedMetaHasPrimaryMedia(meta, s.workDir) {
			return wrapRemoteDegradedMsg("源站未返回可用媒体文件，已保留本地原文件")
		}
		s.stageCapture.meta = meta
		s.stageCapture.hasMeta = true
		s.finalSaved = true
		return nil
	}
	if s.hasProtectedLocal {
		saved, err := s.mgr.commitStagedItemSwap(
			s.itemDir, s.previous, true, meta, s.workDir, s.mode, s.forceOverwrite, relocatedV1Rels...,
		)
		if err != nil {
			return err
		}
		if s.task != nil {
			s.task.ItemKey = saved.ItemKey
		}
		s.finalSaved = true
		return nil
	}
	saved, err := s.mgr.lib.SaveItem(s.itemDir, meta)
	if err != nil {
		return err
	}
	if s.task != nil {
		s.task.ItemKey = saved.ItemKey
	}
	s.finalSaved = true
	return nil
}

// Close completes the RAII transaction:
//   - For stageOnly conflict capture sessions: does NOT delete the persistent
//     conflict stage dir or mutate item.json/library.db (StageConflictSnapshot
//     owns cleanup on error).
//   - For protected sessions: syncs stage subtask progress/attempts/errors back
//     onto the owner task, untracks the active stage directory, and removes the
//     temporary .trace-stage-* directory (never touching V1 on error).
//   - For unprotected sessions: if execution returned an error before Commit
//     and a partial metadata builder was registered, persists the partial
//     item.json via lib.SaveItem.
func (s *workSwapSession) Close(ctx context.Context, resultPtr *error) {
	if s == nil || s.closed {
		return
	}
	s.closed = true

	var runErr error
	if resultPtr != nil {
		runErr = *resultPtr
	}

	if s.stageCapture != nil {
		return
	}

	if s.hasProtectedLocal {
		if s.task != nil {
			syncStageSubtaskToOwner(s.task, &s.stageSub, runErr)
		}
		if s.untrackStage != nil {
			s.untrackStage()
			s.untrackStage = nil
		}
		_ = library.RemoveTempSubdirSafe(s.itemDir, s.workDir)
		return
	}

	if runErr == nil || s.finalSaved || s.partialMetaBuilder == nil {
		return
	}
	partialMeta := s.partialMetaBuilder(runErr)
	preserveUserRecheckDecisions(&partialMeta, s.previous, s.exists, s.mode)
	saved, sErr := s.mgr.lib.SaveItem(s.itemDir, partialMeta)
	if sErr != nil {
		if !isSiteStopError(runErr) && (ctx == nil || ctx.Err() == nil) && resultPtr != nil {
			*resultPtr = sErr
		}
		return
	}
	if s.task != nil {
		s.task.ItemKey = saved.ItemKey
	}
}
