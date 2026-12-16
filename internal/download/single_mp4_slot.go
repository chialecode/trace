package download

import (
	"context"
	"math"
	"os"
	"path/filepath"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

type singleMP4ValidateKind uint8

const (
	singleMP4ValidateStandard singleMP4ValidateKind = iota
	singleMP4ValidateLivePhoto
	singleMP4ValidateAudio
)

// singleMP4SlotReq configures cacheSingleMP4Slot for progressive single-MP4
// (video, Live Photo motion, animated GIF MP4, or audio-only MP4) caching
// across Douyin, Weibo, and X while preserving each site's exact transport,
// claim, error-reporting, and MP4 validation semantics.
type singleMP4SlotReq struct {
	Task             *Task
	ItemDir          string
	Previous         library.ItemMetadata
	Exists           bool
	Role             string
	RelPath          string
	URLs             []string
	ExpectedDuration int
	FallbackW        int
	FallbackH        int
	IsGIF            bool
	OmitDimensions   bool

	Transport   site.MediaTransportSpec
	RefreshURLs func() ([]string, error)
	// Download overrides the default m.downloadWithTransportRefresh step when a
	// site requires custom resolution/fallback (such as Douyin's play-redirect
	// and set_token fallback).
	Download func(stagingPath string) error

	ValidateKind singleMP4ValidateKind
	MP4Opts      SingleMP4Options

	// Per-site behavioral hooks preserving exact legacy semantics:
	ProbeExistingSummary  bool
	SkipClaimInSwapStage  bool
	LegacyStagingSuffix   string
	ResetIfNoStagingFile  bool
	MarkInterrupted       bool
	RecordFileErrorOnFail bool
}

// cacheSingleMP4Slot executes the unified single-MP4 caching pipeline:
// existing valid local file reuse, claim/staging setup, download with refresh,
// MP4/QuickTime/audio validation, atomic rename, temp-progress cleanup, and
// completed library.MediaFile construction.
func (m *Manager) cacheSingleMP4Slot(ctx context.Context, req singleMP4SlotReq) (*library.MediaFile, MuxTrackSummary, error) {
	inSwapStage := isSwapStageDir(req.ItemDir)
	if !inSwapStage && req.Exists && mediaIsValid(req.Previous, req.RelPath) {
		for _, mf := range req.Previous.Media {
			if mf.Path == req.RelPath {
				if req.IsGIF {
					mf.GIF = true
				}
				m.setFileProgress(req.Task, req.Role, req.RelPath, "completed", mf.Bytes, mf.Bytes, 0)
				cp := mf
				var sum MuxTrackSummary
				if req.ProbeExistingSummary {
					if full, rErr := library.ResolveItemPath(req.Previous.ItemDir, req.RelPath); rErr == nil {
						if probed, pErr := InspectMP4StructureContext(ctx, full); pErr == nil {
							sum = probed
						}
					}
				}
				return &cp, sum, nil
			}
		}
	}

	writeRel := req.RelPath
	if inSwapStage {
		writeRel = stagedRelPath(req.RelPath)
	}
	fullPath, err := library.ResolveItemPath(req.ItemDir, writeRel)
	if err != nil {
		return nil, MuxTrackSummary{}, err
	}
	if inSwapStage && req.SkipClaimInSwapStage {
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
			return nil, MuxTrackSummary{}, err
		}
	} else {
		if err := m.claimTaskFile(req.Task, req.ItemDir, writeRel, fullPath); err != nil {
			return nil, MuxTrackSummary{}, err
		}
	}

	rawRel := writeRel + stageSuffix
	stagingPath := fullPath + stageSuffix
	if !inSwapStage && req.LegacyStagingSuffix != "" {
		m.adoptLegacyStaging(req.Task, req.ItemDir, req.RelPath, req.LegacyStagingSuffix, stageSuffix)
	}
	if req.ResetIfNoStagingFile && !fileOrPartExists(stagingPath) {
		m.resetFileProgress(req.Task, req.RelPath)
	}
	m.setFileProgress(req.Task, req.Role, req.RelPath, "downloading", 0, 0, 0)

	var dlErr error
	if req.Download != nil {
		dlErr = req.Download(stagingPath)
	} else {
		_, _, dlErr = m.downloadWithTransportRefresh(ctx, req.Transport, req.URLs, stagingPath, req.Role, req.Task, req.RefreshURLs)
	}
	if dlErr != nil {
		if ctx.Err() == nil && !fileOrPartExists(stagingPath) {
			m.removeTempTaskProgress(req.Task, rawRel)
		}
		if req.MarkInterrupted {
			m.markVideoDownloadInterrupted(ctx, req.Task, req.Role, req.RelPath, dlErr)
		} else if req.RecordFileErrorOnFail {
			m.setFileError(req.Task, req.Role, req.RelPath, classifyDownloadError(dlErr))
		} else {
			m.setFileProgress(req.Task, req.Role, req.RelPath, "failed", 0, 0, 0)
		}
		return nil, MuxTrackSummary{}, dlErr
	}

	var verifyDownloaded, verifyTotal int64
	if req.MarkInterrupted && req.Task != nil {
		verifyDownloaded, verifyTotal = req.Task.BytesDownloaded, req.Task.TotalBytes
	}
	m.setFileProgress(req.Task, req.Role, req.RelPath, "verifying", verifyDownloaded, verifyTotal, 0)

	var summary MuxTrackSummary
	var vErr error
	switch req.ValidateKind {
	case singleMP4ValidateLivePhoto:
		summary, _, vErr = EnsureLivePhotoMP4Context(ctx, stagingPath, float64(req.ExpectedDuration))
	case singleMP4ValidateAudio:
		summary, vErr = EnsureSingleAudioMP4Context(ctx, stagingPath, float64(req.ExpectedDuration), req.MP4Opts)
	default:
		summary, vErr = EnsureSingleMP4WithOptionsContext(ctx, stagingPath, float64(req.ExpectedDuration), req.MP4Opts)
	}
	if vErr != nil {
		if ctx.Err() == nil {
			_ = os.Remove(stagingPath)
			m.removeTempTaskProgress(req.Task, rawRel)
			if !req.MarkInterrupted && req.RecordFileErrorOnFail {
				m.setFileError(req.Task, req.Role, req.RelPath, vErr.Error())
			} else {
				m.setFileProgress(req.Task, req.Role, req.RelPath, "failed", 0, 0, 0)
			}
		}
		return nil, MuxTrackSummary{}, vErr
	}

	if err := ctx.Err(); err != nil {
		return nil, MuxTrackSummary{}, err
	}
	if err := os.Rename(stagingPath, fullPath); err != nil {
		return nil, MuxTrackSummary{}, err
	}
	m.removeTempTaskProgress(req.Task, rawRel)

	dur := int(math.Round(summary.DurationSec))
	if dur <= 0 {
		dur = req.ExpectedDuration
	}
	var w, h int
	if !req.OmitDimensions {
		w, h = summary.Width, summary.Height
		if w <= 0 {
			w = req.FallbackW
		}
		if h <= 0 {
			h = req.FallbackH
		}
	}
	m.setFileProgress(req.Task, req.Role, req.RelPath, "completed", summary.FileBytes, summary.FileBytes, 0)
	return &library.MediaFile{
		Role:     req.Role,
		Path:     req.RelPath,
		GIF:      req.IsGIF,
		Bytes:    summary.FileBytes,
		SHA256:   summary.SHA256,
		Width:    w,
		Height:   h,
		Duration: dur,
	}, summary, nil
}
