package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/transfer"
)

// TransferKindLocalImport identifies a native offline local Bilibili video import job.
const TransferKindLocalImport = "local_import"

// StartLocalBilibiliScan scans a local Bilibili video folder (read-only) in the
// background; the job transitions to TransferReady with a LocalBilibiliScanPlan.
func (b *Backend) StartLocalBilibiliScan(path string, opts LocalBilibiliScanOptions) (TransferJob, error) {
	if err := b.requireDesktop(); err != nil {
		return TransferJob{}, err
	}
	path = strings.Trim(strings.TrimSpace(path), `"`)
	if path == "" {
		return TransferJob{}, errors.New("请填写要导入的本地视频文件夹")
	}
	st, job, ctx, cancel := b.newTransferJob(TransferKindLocalImport, path, b.lib.CacheDir(), TransferScanning)
	started := b.goBg(func(context.Context) {
		defer cancel()
		plan, err := b.ScanLocalBilibiliVideos(ctx, path, opts, b.transferProgress(st))
		b.finishTransfer(st, err, func(j *TransferJob) {
			if err == nil {
				cp := cloneLocalBilibiliScanPlan(plan)
				st.localPlan = &cp
				j.LocalScan = &LocalBilibiliScanSummary{
					ReadyCount:            plan.ReadyCount,
					PendingAutoCacheCount: plan.PendingAutoCacheCount,
					SilentM4SCount:        plan.SilentM4SCount,
					AlreadyCachedCount:    plan.AlreadyCachedCount,
					EmptyDirCount:         plan.EmptyDirCount,
					ErrorCount:            plan.ErrorCount,
					ReadyBytes:            plan.ReadyBytes,
				}
			}
		})
		if err == nil {
			b.logInfo(fmt.Sprintf("local bilibili scan: layout=%s ready=%d pending_auto=%d silent_m4s=%d cached=%d empty=%d errors=%d",
				plan.Layout, plan.ReadyCount, plan.PendingAutoCacheCount, plan.SilentM4SCount, plan.AlreadyCachedCount, plan.EmptyDirCount, plan.ErrorCount))
		}
	})
	if !started {
		cancel()
		b.finishTransfer(st, context.Canceled, nil)
		return TransferJob{}, errors.New("后端正在关闭")
	}
	return job, nil
}

// LocalBilibiliScanPlan returns a deep copy of the ready scan plan for jobID.
func (b *Backend) LocalBilibiliScanPlan(jobID string) (LocalBilibiliScanPlan, bool) {
	t := b.transfers()
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.jobs[jobID]
	if !ok || st.localPlan == nil {
		return LocalBilibiliScanPlan{}, false
	}
	return cloneLocalBilibiliScanPlan(*st.localPlan), true
}

// StartLocalBilibiliImport runs lossless staging and atomic library import for
// a previously scanned local video job. Source files are never deleted or altered.
func (b *Backend) StartLocalBilibiliImport(jobID string, opts LocalBilibiliImportOptions) (TransferJob, error) {
	if err := b.requireDesktop(); err != nil {
		return TransferJob{}, err
	}
	t := b.transfers()
	t.mu.Lock()
	st, ok := t.jobs[jobID]
	if !ok || st.localPlan == nil || st.job.Status != TransferReady {
		t.mu.Unlock()
		return TransferJob{}, errors.New("这次扫描已失效，请重新扫描")
	}
	plan := cloneLocalBilibiliScanPlan(*st.localPlan)
	prevCancel := st.cancel
	ctx, cancel := context.WithCancel(b.bgCtx)
	st.cancel = cancel
	st.job.Status = TransferRunning
	st.job.FinishedAt = ""
	st.job.Progress = transfer.Progress{}
	st.job.SpeedBps = 0
	st.job.Error = ""
	st.lastAt, st.lastByte = time.Now(), 0
	job := cloneTransferJob(st.job)
	t.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	b.events.Publish(EventTransferUpdated, jobID)
	started := b.goBg(func(context.Context) {
		defer cancel()
		sum, err := b.ApplyLocalBilibiliImport(ctx, plan, opts, b.transferProgress(st))
		b.finishTransfer(st, err, func(j *TransferJob) {
			s := cloneLocalImportSummary(sum)
			j.LocalSummary = &s
		})
		b.logInfo(fmt.Sprintf("local bilibili import finished: imported=%d supplemented=%d skipped=%d silent_m4s=%d faststart=%d covers=%d subs=%d files=%d errors=%d",
			sum.Imported, sum.Supplemented, sum.Skipped, sum.SilentM4SConverted, sum.FastStartRelocated, sum.CoversExtracted, sum.SubtitlesConverted, sum.Files, len(sum.Errors)))
	})
	if !started {
		cancel()
		b.finishTransfer(st, context.Canceled, nil)
		return TransferJob{}, errors.New("后端正在关闭")
	}
	return job, nil
}

func cloneLocalImportSummary(s LocalBilibiliImportSummary) LocalBilibiliImportSummary {
	if len(s.Errors) > 0 {
		s.Errors = append([]string(nil), s.Errors...)
	}
	return s
}

func cloneLocalBilibiliScanPlan(p LocalBilibiliScanPlan) LocalBilibiliScanPlan {
	if len(p.Authors) > 0 {
		p.Authors = append([]LocalBilibiliAuthorSummary(nil), p.Authors...)
	}
	if len(p.Subscriptions) > 0 {
		p.Subscriptions = append([]LocalBilibiliSubscriptionSummary(nil), p.Subscriptions...)
	}
	if len(p.Candidates) > 0 {
		cands := make([]LocalBilibiliCandidate, len(p.Candidates))
		for i, c := range p.Candidates {
			if len(c.Parts) > 0 {
				parts := make([]LocalBilibiliPart, len(c.Parts))
				for j, part := range c.Parts {
					if len(part.Codecs) > 0 {
						part.Codecs = append([]string(nil), part.Codecs...)
					}
					if len(part.Handlers) > 0 {
						part.Handlers = append([]string(nil), part.Handlers...)
					}
					if len(part.Subtitles) > 0 {
						part.Subtitles = append([]LocalBilibiliSubtitle(nil), part.Subtitles...)
					}
					parts[j] = part
				}
				c.Parts = parts
			}
			cands[i] = c
		}
		p.Candidates = cands
	}
	return p
}
