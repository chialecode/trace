package download

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// DouyinWorkEnqueueRequest specifies a Douyin video or image/mixed note to enqueue for local caching.
type DouyinWorkEnqueueRequest struct {
	AwemeID string            `json:"awemeId"`
	Kind    string            `json:"kind,omitempty"`   // optional hint: "video" or "dynamic"/"note"
	Source  string            `json:"source,omitempty"` // "manual" or "auto"
	Plan    *WorkDownloadPlan `json:"-"`
	// ForUID and ForName are the account the work is cached for when it
	// came from that account's works list (subscription, cache queue, user
	// page). A work by someone else there is a co-creation: a new item goes
	// to this account's folder with via collab (DEC-063).
	ForUID  string `json:"forUid,omitempty"`
	ForName string `json:"forName,omitempty"`
}

// EnqueueDouyinWork resolves (or accepts a pre-planned) Douyin video or note and enqueues a download task.
func (m *Manager) EnqueueDouyinWork(ctx context.Context, req DouyinWorkEnqueueRequest) (Task, error) {
	awemeID := strings.TrimSpace(req.AwemeID)
	if awemeID == "" && req.Plan != nil {
		awemeID = strings.TrimSpace(req.Plan.TargetID)
	}
	if awemeID == "" || library.SanitizeFileName(awemeID) != awemeID {
		return Task{}, &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的抖音作品 ID",
		}
	}

	return m.enqueueWorkPlan(ctx, workEnqueueSpec{
		Site:             site.Douyin,
		AuthAction:       "download:douyin",
		RawTarget:        awemeID,
		Source:           req.Source,
		Plan:             req.Plan,
		NoPlannerMessage: "抖音下载规划器尚未初始化",
		FallbackDegradedItemKey: func(rawTarget string) string {
			return "douyin:video:" + rawTarget
		},
		PrepareTask: func(_ context.Context, plan *WorkDownloadPlan, _ string, _ bool, source string) (Task, error) {
			kind := normalizeDouyinTaskKind(firstNonEmptyStr(plan.Kind, req.Kind), len(plan.Pages) > 0)
			plan.Kind = kind

			normUID, err := site.NormalizeUID(site.Douyin, plan.AuthorUID)
			if err != nil {
				return Task{}, &site.Error{
					Site:    site.Douyin,
					Kind:    site.ErrKindSchemaChanged,
					Message: "抖音作品缺少有效作者标识",
				}
			}
			plan.AuthorUID = normUID
			if len(plan.Transport.AllowedDomains) == 0 {
				plan.Transport = site.DouyinVODTransport("", false)
			}

			cacheRoot := m.lib.CacheDir()
			itemDir, err := library.EnsureWithinRoot(cacheRoot, filepath.Join(cacheRoot, "douyin", site.DouyinAuthorDir(normUID), "works", plan.TargetID))
			if err != nil {
				return Task{}, err
			}
			itemKey := library.CanonicalItemKey("douyin", kind, plan.TargetID)
			var via *library.ItemVia
			if existing, exists, gErr := m.fetchExistingAnyKind(itemKey); gErr == nil && exists && existing.ItemDir != "" {
				itemDir = existing.ItemDir
				if existing.Via != nil {
					cp := *existing.Via
					via = &cp
				}
			} else if forUID, fErr := site.NormalizeUID(site.Douyin, req.ForUID); fErr == nil && forUID != normUID {
				if dir, dErr := library.EnsureWithinRoot(cacheRoot, filepath.Join(cacheRoot, "douyin", site.DouyinAuthorDir(forUID), "works", plan.TargetID)); dErr == nil {
					itemDir = dir
					via = &library.ItemVia{Reason: library.ViaCollab, Site: string(site.Douyin), UID: forUID, Name: strings.TrimSpace(req.ForName)}
				}
			}

			coverDisplay := ""
			if len(plan.CoverURLs) > 0 {
				coverDisplay = sanitizeStoredURL(plan.CoverURLs[0])
			}
			title := firstNonEmptyStr(plan.Title, plan.Desc, "抖音作品 "+plan.TargetID)

			return Task{
				Site:        string(site.Douyin),
				Kind:        kind,
				Source:      source,
				TargetID:    plan.TargetID,
				Page:        1,
				Title:       title,
				AuthorUID:   normUID,
				AuthorName:  plan.AuthorName,
				AuthorFace:  sanitizeStoredURL(plan.AuthorFace),
				CoverURL:    coverDisplay,
				QualityHint: plan.DowngradeHint,
				ItemKey:     itemKey,
				ItemDir:     itemDir,
				Via:         via,
			}, nil
		},
	})
}

func normalizeDouyinTaskKind(raw string, hasPages bool) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "dynamic", "note", "image_note", "images":
		return "dynamic"
	case "video", "single_mp4":
		if hasPages {
			return "dynamic"
		}
		return "video"
	default:
		if hasPages {
			return "dynamic"
		}
		return "video"
	}
}

// musicFailureReason is the missing-music reason: the error class plus the
// site error's own words (a refused host, a status), which name no signed
// URL, so a partial note says why its music failed.
func musicFailureReason(err error) string {
	reason := fmt.Sprintf("配乐下载失败 (%s)", classifyDownloadError(err))
	var se *site.Error
	if errors.As(err, &se) {
		if msg := strings.TrimSpace(se.Message); msg != "" {
			reason += "：" + msg
		}
	}
	return reason
}

func douyinWorkPlanFetchSpec(taskID, targetID, source string) workPlanFetchSpec {
	return workPlanFetchSpec{
		Site:             site.Douyin,
		AuthAction:       "download:douyin",
		TaskID:           taskID,
		TargetID:         targetID,
		Source:           source,
		NoPlannerMessage: "抖音下载规划器尚未初始化",
		HasUsableInitial: func(initial WorkDownloadPlan) bool {
			return initial.TargetID != "" || len(initial.VideoURLs) > 0 || len(initial.OriginalURLs) > 0 || len(initial.Pages) > 0
		},
		NormalizePlan: func(plan *WorkDownloadPlan, fetchedFresh bool) {
			if fetchedFresh && len(plan.Transport.AllowedDomains) == 0 {
				plan.Transport = site.DouyinVODTransport("", false)
			}
		},
	}
}

func (m *Manager) consumeInitialOrFetchDouyinPlan(ctx context.Context, taskID, targetID string) (WorkDownloadPlan, WorkPlanner, error) {
	return m.consumeOrFetchWorkPlan(ctx, douyinWorkPlanFetchSpec(taskID, targetID, ""))
}

func (m *Manager) executeDouyinTask(ctx context.Context, t *Task) error {
	unlock, err := m.lockItem(ctx, "douyin:"+t.TargetID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	ctx, plan, planner, err := m.prepareWorkTaskPlan(
		ctx,
		t,
		douyinWorkPlanFetchSpec(t.TaskID, t.TargetID, t.Source),
		firstNonEmptyStr(t.ItemKey, "douyin:video:"+t.TargetID),
	)
	if err != nil {
		return err
	}

	normUID, err := site.NormalizeUID(site.Douyin, firstNonEmptyStr(plan.AuthorUID, t.AuthorUID))
	if err != nil {
		return &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindSchemaChanged,
			Message: "抖音作品缺少有效作者标识",
		}
	}
	plan.AuthorUID = normUID
	t.AuthorUID = normUID

	kind := normalizeDouyinTaskKind(firstNonEmptyStr(plan.Kind, t.Kind), len(plan.Pages) > 0)
	plan.Kind = kind
	t.Kind = kind
	if kind == "dynamic" {
		return m.executeDouyinNoteTask(ctx, t, plan, planner)
	}
	return m.executeDouyinVideoTask(ctx, t, plan, planner)
}

// douyinItemVia is the via of a Douyin item: an existing item keeps its own;
// a new one stored under the folder of the account it was cached for
// (Task.Via) records that account as a co-creator.
func (m *Manager) douyinItemVia(t *Task, previous library.ItemMetadata, exists bool, itemDir string) *library.ItemVia {
	if exists && previous.Via != nil {
		return previous.Via
	}
	if t.Via == nil || t.Via.UID == "" {
		return nil
	}
	root := m.lib.CacheDir()
	want, err := library.EnsureWithinRoot(root, filepath.Join(root, "douyin", site.DouyinAuthorDir(t.Via.UID), "works", t.TargetID))
	if err != nil || !strings.EqualFold(filepath.Clean(want), filepath.Clean(itemDir)) {
		return nil
	}
	v := *t.Via
	return &v
}

func (m *Manager) resolveDouyinItemDir(t *Task, kind, normUID, awemeID string) (library.ItemMetadata, bool, string, error) {
	itemKey := library.CanonicalItemKey("douyin", kind, awemeID)
	defaultDir := filepath.Join(m.lib.CacheDir(), "douyin", site.DouyinAuthorDir(normUID), "works", awemeID)
	return m.resolveWorkItemDir(t, itemKey, defaultDir)
}

func (m *Manager) makeSinglePlanRefresher(ctx context.Context, targetID string, planner WorkPlanner) func() (WorkDownloadPlan, error) {
	return m.makeSinglePlanRefresherForSite(ctx, site.Douyin, targetID, planner)
}
