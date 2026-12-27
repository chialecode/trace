package download

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

// bilibiliPartRefresher lazily refreshes a Bilibili PlayPlan at most once per
// part download and hands out candidate-matched URL refreshers for DASH video,
// DASH audio, and durl streams.
type bilibiliPartRefresher struct {
	mgr         *Manager
	bvid        string
	cid         int64
	opts        site.PlaySelectionOptions
	initialMode string
	refreshed   *site.PlayPlan
}

func newBilibiliPartRefresher(
	mgr *Manager,
	bvid string,
	cid int64,
	opts site.PlaySelectionOptions,
	initialMode string,
) *bilibiliPartRefresher {
	return &bilibiliPartRefresher{
		mgr:         mgr,
		bvid:        bvid,
		cid:         cid,
		opts:        opts,
		initialMode: initialMode,
	}
}

func (r *bilibiliPartRefresher) refresh(ctx context.Context) (site.PlayPlan, error) {
	if r.refreshed != nil {
		return *r.refreshed, nil
	}
	if r.mgr == nil {
		return site.PlayPlan{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindAuthRequired, Endpoint: "download:video", Message: "尚未登录哔哩哔哩账号"}
	}
	if r.mgr.client == nil {
		return site.PlayPlan{}, r.mgr.requireBiliAuth("download:video")
	}
	fresh, err := r.mgr.client.PlayURL(ctx, r.bvid, r.cid, r.opts)
	if err == nil {
		r.refreshed = &fresh
	}
	return fresh, err
}

func (r *bilibiliPartRefresher) videoURLsFor(ctx context.Context, cand site.SelectedVideoStream) func() ([]string, error) {
	return func() ([]string, error) {
		fresh, err := r.refresh(ctx)
		if err != nil {
			return nil, err
		}
		if fresh.Mode != r.initialMode {
			return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "续传地址的画质或编码发生变化，已保留断点"}
		}
		matched, ok := fresh.VideoStreamMatching(cand.Quality, cand.CodecID, cand.Codecs)
		if !ok {
			return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "续传地址的画质或编码发生变化，已保留断点"}
		}
		return matched.URLs, nil
	}
}

func (r *bilibiliPartRefresher) audioURLsFor(ctx context.Context, cand site.SelectedAudioStream) func() ([]string, error) {
	return func() ([]string, error) {
		fresh, err := r.refresh(ctx)
		if err != nil {
			return nil, err
		}
		matched, ok := fresh.AudioStreamMatching(cand.Quality, cand.Codecs)
		if !ok {
			return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "续传地址的音质或编码发生变化，已保留断点"}
		}
		return matched.URLs, nil
	}
}

// protectedTempTracker tracks temporary staging artifacts created during a
// protected live Bilibili part download (Invariant #5) so terminal failures
// before verified MP4 swap clean up all owned temp files without leaving
// orphans on disk, while pause/stop preserves resume state.
type protectedTempTracker struct {
	mgr          *Manager
	task         *Task
	itemDir      string
	localPage    int
	mp4Rel       string
	active       bool
	intermediate []library.MediaFile
	createdHigh  string
	muxStarted   bool
	stageRel     string
	swapped      bool
}

func newProtectedTempTracker(mgr *Manager, task *Task, itemDir string, localPage int, mp4Rel string, active bool) *protectedTempTracker {
	return &protectedTempTracker{
		mgr:       mgr,
		task:      task,
		itemDir:   itemDir,
		localPage: localPage,
		mp4Rel:    mp4Rel,
		active:    active,
	}
}

func (tr *protectedTempTracker) addIntermediate(mf library.MediaFile) {
	if tr == nil {
		return
	}
	tr.intermediate = append(tr.intermediate, mf)
}

func (tr *protectedTempTracker) setCreatedHigh(rel string) {
	if tr == nil {
		return
	}
	tr.createdHigh = rel
}

func (tr *protectedTempTracker) markMuxStarted() {
	if tr == nil {
		return
	}
	tr.muxStarted = true
}

func (tr *protectedTempTracker) setStageRel(rel string) {
	if tr == nil {
		return
	}
	tr.stageRel = rel
}

func (tr *protectedTempTracker) markSwapped() {
	if tr == nil {
		return
	}
	tr.swapped = true
}

func (tr *protectedTempTracker) cleanupOnFailure(ctx context.Context, err error) {
	if tr == nil || tr.mgr == nil || err == nil || !tr.active || tr.swapped || isPauseOrStopDownloadError(ctx, err) {
		return
	}
	// Under hasProtectedLocal == true (e.g. kind=upgrade), item.json is never
	// mutated before verified MP4 replacement (Invariant #5). Clean up newly
	// created or previously paused temp staging files owned by this task on
	// terminal failure so untracked .trace-*.m4s/.part files are never left
	// orphaned on disk to trigger ErrKindStorage later.
	for _, media := range tr.intermediate {
		if !isTempStagingPath(media.Path) {
			continue
		}
		tr.mgr.removeProtectedTempFile(tr.task, tr.itemDir, media.Path)
	}
	if tr.createdHigh != "" {
		tr.mgr.removeProtectedTempFile(tr.task, tr.itemDir, tr.createdHigh)
	}
	if tr.muxStarted {
		if full, rErr := library.ResolveItemPath(tr.itemDir, tr.mp4Rel+storage.TempSuffix); rErr == nil {
			_ = os.Remove(full)
		}
	}
	if tr.stageRel != "" && isTempStagingPath(tr.stageRel) {
		tr.mgr.removeProtectedTempFile(tr.task, tr.itemDir, tr.stageRel)
	}
	// Also clean any remaining owned temp staging files for this page carried
	// over from an earlier paused run (e.g. pause after video_stream + partial
	// audio_stream, then resume hits a terminal error on video_stream).
	if tr.task == nil {
		return
	}
	pageTempPrefix := storage.TempPrefix + fmt.Sprintf("P%02d.", tr.localPage)
	stageID := taskFileIdentity(tr.mp4Rel + stageSuffix)
	ownedPageTemps := tr.task.fileLedger().ownedMatchingRels(tr.itemDir, func(rel string) bool {
		return isTempStagingPath(rel) && (strings.HasPrefix(rel, pageTempPrefix) || rel == stageID)
	})
	for _, rel := range ownedPageTemps {
		tr.mgr.removeProtectedTempFile(tr.task, tr.itemDir, rel)
	}
}

// bilibiliPartMediaRequest configures downloadBilibiliPartMedia for both live
// in-place caching (cacheVideoPartWithDetail) and conflict staging
// (stageSingleBilibiliPart).
type bilibiliPartMediaRequest struct {
	BVID         string
	CID          int64
	LocalPage    int
	LogPage      int
	Duration     int
	MP4Rel       string
	MP4Target    string
	WorkDir      string
	Staged       bool
	Plan         site.PlayPlan
	PlayOpts     site.PlaySelectionOptions
	DownloadTask *Task
	LogTask      *Task

	// Live in-place state (unused when Staged == true):
	LiveMeta          *library.ItemMetadata
	RecoveringPartial bool
	HasProtectedLocal bool
	Upgrade           bool
	VideoUpgraded     bool
	AudioFirst        bool
	OldAudioQuality   int
	AllowHighFallback bool
	Tracker           *protectedTempTracker

	// Monotonic local Hi-Res/Dolby sidecar audio preservation when !isHigh:
	PreserveSidecar      bool
	PreserveSidecarMeta  library.ItemMetadata
	PreserveSidecarDir   string
	PreserveSidecarAudio library.PartAudioInfo
}

func (r bilibiliPartMediaRequest) logPage() int {
	if r.LogPage > 0 {
		return r.LogPage
	}
	return r.LocalPage
}

func (r bilibiliPartMediaRequest) logTask() *Task {
	if r.LogTask != nil {
		return r.LogTask
	}
	return r.DownloadTask
}

func (r bilibiliPartMediaRequest) deliverablePath(rel string) (string, error) {
	if r.Staged {
		return stagedFullPath(r.WorkDir, rel)
	}
	return filepath.Join(r.WorkDir, rel), nil
}

type bilibiliPartMediaResult struct {
	PartVideo       library.PartVideoInfo
	PartAudio       library.PartAudioInfo
	Summary         MuxTrackSummary
	NewMedia        []library.MediaFile
	Intermediate    []library.MediaFile
	VideoStreamRel  string
	ReadyPath       string
	StageRelToClean string
}

// downloadBilibiliPartMedia executes the shared Bilibili part media pipeline:
// PlayURL refresh, DASH codec fallback, Hi-Res/Dolby sidecar download +
// defragmentation + monotonic preservation + AAC fallback, DASH muxing +
// validation (or durl single-MP4 download + validation), and summary backfill.
func (m *Manager) downloadBilibiliPartMedia(
	ctx context.Context,
	req bilibiliPartMediaRequest,
) (bilibiliPartMediaResult, error) {
	refresher := newBilibiliPartRefresher(m, req.BVID, req.CID, req.PlayOpts, req.Plan.Mode)
	res := bilibiliPartMediaResult{
		PartVideo: library.PartVideoInfo{
			Quality:     req.Plan.Video.Quality,
			QualityName: req.Plan.Video.QualityName,
			CodecID:     req.Plan.Video.CodecID,
			Codecs:      req.Plan.Video.Codecs,
			Width:       req.Plan.Video.Width,
			Height:      req.Plan.Video.Height,
			FrameRate:   req.Plan.Video.FrameRate,
			Bitrate:     int64(req.Plan.Video.Bandwidth),
		},
	}

	if req.Plan.Mode == "dash" {
		var vPath, aPath string
		downloadVideo := func() error {
			gotPath, err := m.downloadBilibiliDASHVideo(ctx, req, refresher, &res)
			if err != nil {
				return err
			}
			vPath = gotPath
			return nil
		}
		downloadAudio := func() error {
			gotPath, err := m.downloadBilibiliDASHAudio(ctx, req, refresher, &res)
			if err != nil {
				return err
			}
			aPath = gotPath
			return nil
		}

		// Audio-only upgrades (e.g. already-4K video upgrading 30232 -> 30280 or
		// Hi-Res/Dolby) validate and download audio first so a strictAudioFloor
		// failure exits fast without downloading multi-MB video streams first.
		if req.AudioFirst {
			if err := downloadAudio(); err != nil {
				return bilibiliPartMediaResult{}, err
			}
			if err := downloadVideo(); err != nil {
				return bilibiliPartMediaResult{}, err
			}
		} else {
			if err := downloadVideo(); err != nil {
				return bilibiliPartMediaResult{}, err
			}
			if err := downloadAudio(); err != nil {
				return bilibiliPartMediaResult{}, err
			}
		}

		var muxOut string
		if req.Staged {
			muxOut = storage.TempSiblingPath(req.MP4Target)
		} else {
			m.setFileProgress(req.DownloadTask, "video", req.MP4Rel, "verifying", 0, 0, 0)
			req.Tracker.markMuxStarted()
			muxOut = req.MP4Target + storage.TempSuffix
		}
		summary, err := MuxDASHFilesContext(ctx, vPath, aPath, muxOut)
		// A complete HTTP download can still be a short transcode. Only switch
		// codec when the audio independently agrees with the page duration.
		for ctx.Err() == nil && shortDASHVideo(err, req.Duration) {
			next, remaining, ok := nextVideoCodec(req.Plan, res.PartVideo.CodecID)
			if !ok {
				break
			}
			if req.Staged {
				_ = os.Remove(vPath)
			}
			m.logf("INFO", "download short video fallback: site=bilibili task=%s page=P%02d qn=%d from_codec=%d to_codec=%d",
				taskLogID(req.logTask()), req.logPage(), next.Quality, res.PartVideo.CodecID, streamCodecID(next))
			req.Plan.Video, req.Plan.FallbackVideos = next, remaining
			if err = downloadVideo(); err != nil {
				return bilibiliPartMediaResult{}, err
			}
			summary, err = MuxDASHFilesContext(ctx, vPath, aPath, muxOut)
		}
		if shortDASHVideo(err, req.Duration) && !req.Staged && req.DownloadTask != nil && req.DownloadTask.allowAudioTail && req.LiveMeta != nil && !mediaIsValid(*req.LiveMeta, req.MP4Rel) {
			summary, err = muxDASH(ctx, vPath, aPath, muxOut, req.Duration)
		}
		if err == nil {
			err = validateVideoOutput(summary, req.Duration, aPath != "")
		}
		if err != nil {
			var validation *MP4ValidationError
			if errors.As(err, &validation) {
				v := res.PartVideo
				m.logf("WARN", "download DASH validation: task=%s page=P%02d expected_s=%d video_s=%.2f audio_s=%.2f qn=%d codec=%d size=%dx%d audio_qn=%d", taskLogID(req.logTask()), req.logPage(), req.Duration, max(validation.videoSec, summary.VideoDurSec), max(validation.audioSec, summary.AudioDurSec), v.Quality, v.CodecID, v.Width, v.Height, res.PartAudio.Quality)
			}
			if req.Staged {
				_ = os.Remove(muxOut)
			} else {
				m.setFileProgress(req.DownloadTask, "video", req.MP4Rel, "failed", 0, 0, 0)
			}
			return bilibiliPartMediaResult{}, err
		}
		if err := ctx.Err(); err != nil {
			if req.Staged {
				_ = os.Remove(muxOut)
			}
			return bilibiliPartMediaResult{}, err
		}
		if req.Staged {
			if err := os.Rename(muxOut, req.MP4Target); err != nil {
				_ = os.Remove(muxOut)
				return bilibiliPartMediaResult{}, err
			}
			_ = os.Remove(vPath)
			if aPath != "" {
				_ = os.Remove(aPath)
			}
			res.ReadyPath = req.MP4Target
		} else {
			res.ReadyPath = muxOut
		}
		res.Summary = summary
	} else {
		if err := m.downloadBilibiliDurlMP4(ctx, req, refresher, &res); err != nil {
			return bilibiliPartMediaResult{}, err
		}
	}

	backfillBilibiliPartVideoFromSummary(&res.PartVideo, res.Summary, req.Plan.Mode != "dash")
	return res, nil
}

func (m *Manager) downloadBilibiliDASHVideo(
	ctx context.Context,
	req bilibiliPartMediaRequest,
	refresher *bilibiliPartRefresher,
	res *bilibiliPartMediaResult,
) (string, error) {
	videoCandidates := make([]site.SelectedVideoStream, 0, 1+len(req.Plan.FallbackVideos))
	videoCandidates = append(videoCandidates, req.Plan.Video)
	videoCandidates = append(videoCandidates, req.Plan.FallbackVideos...)

	var (
		chosenVideo site.SelectedVideoStream
		chosenRel   string
		vPath       string
		n           int64
		hash        string
		firstErr    error
		lastErr     error
		lastRel     string
		downloaded  bool
	)
	for idx, cand := range videoCandidates {
		// The DASH streams are only material for the MP4: they carry a
		// temporary name the whole time, so an export folder never shows a
		// finished-looking file that is not part of the item (remote.md §6.1).
		legacyV := fmt.Sprintf("P%02d.video-%d-%d.m4s", req.LocalPage, cand.Quality, streamCodecID(cand))
		vRel := m.dashTempRel(req, legacyV)
		if !req.Staged {
			m.adoptLegacyName(req.DownloadTask, req.WorkDir, legacyV, vRel)
		}
		candPath := filepath.Join(req.WorkDir, vRel)
		if !req.Staged {
			m.setFileProgress(req.DownloadTask, "video_stream", vRel, "downloading", 0, 0, 0)
		}
		gotN, gotHash, dErr := m.downloadStreamWithRefresh(ctx, cand.URLs, candPath, req.DownloadTask, refresher.videoURLsFor(ctx, cand))
		if dErr == nil {
			chosenVideo = cand
			chosenRel = vRel
			vPath = candPath
			n = gotN
			hash = gotHash
			downloaded = true
			break
		}
		if firstErr == nil {
			firstErr = dErr
		}
		lastErr = dErr
		lastRel = vRel
		if idx+1 >= len(videoCandidates) || !shouldFallbackBilibiliVideoCodec(ctx, candPath, dErr) {
			break
		}
		nextCand := videoCandidates[idx+1]
		_ = os.Remove(candPath + ".part")
		if !req.Staged {
			m.removeTempTaskProgress(req.DownloadTask, vRel)
		}
		m.logf("INFO", "download codec fallback: site=bilibili task=%s page=P%02d qn=%d from_codec=%d to_codec=%d",
			taskLogID(req.logTask()), req.logPage(), cand.Quality, cand.CodecID, nextCand.CodecID)
	}
	if !downloaded {
		retErr := selectBilibiliVideoFallbackError(firstErr, lastErr)
		if !req.Staged {
			if isSiblingTaskFileOwnedError(retErr) {
				m.removeTempTaskProgress(req.DownloadTask, lastRel)
			} else if req.HasProtectedLocal && !isPauseOrStopDownloadError(ctx, retErr) && !isStorageError(retErr) && isTempStagingPath(lastRel) && taskOwnsRel(req.DownloadTask, req.WorkDir, lastRel) {
				m.removeProtectedTempFile(req.DownloadTask, req.WorkDir, lastRel)
			} else {
				m.markVideoDownloadInterrupted(ctx, req.DownloadTask, "video_stream", lastRel, retErr)
			}
		}
		return "", retErr
	}
	res.VideoStreamRel = chosenRel
	res.PartVideo = library.PartVideoInfo{
		Quality:     chosenVideo.Quality,
		QualityName: chosenVideo.QualityName,
		CodecID:     streamCodecID(chosenVideo),
		Codecs:      chosenVideo.Codecs,
		Width:       chosenVideo.Width,
		Height:      chosenVideo.Height,
		FrameRate:   chosenVideo.FrameRate,
		Bitrate:     int64(chosenVideo.Bandwidth),
	}
	if !req.Staged {
		mf := library.MediaFile{Role: "video_stream", Path: chosenRel, Bytes: n, SHA256: hash}
		res.Intermediate = append(res.Intermediate, mf)
		req.Tracker.addIntermediate(mf)
		if !req.HasProtectedLocal && req.LiveMeta != nil {
			req.LiveMeta.Media = mergeMediaFiles(req.LiveMeta.Media, res.Intermediate)
		}
	}
	return vPath, nil
}

func (m *Manager) downloadBilibiliDASHAudio(
	ctx context.Context,
	req bilibiliPartMediaRequest,
	refresher *bilibiliPartRefresher,
	res *bilibiliPartMediaResult,
) (string, error) {
	if req.Plan.Audio == nil {
		return "", nil
	}
	res.PartAudio = library.PartAudioInfo{Quality: req.Plan.Audio.Quality, Name: req.Plan.Audio.Name, SavedAs: req.MP4Rel}
	mainAudio := req.Plan.Audio
	isHigh := req.Plan.Audio.Quality == 30250 || req.Plan.Audio.Quality == 30251
	var aPath string

	if isHigh {
		rel := fmt.Sprintf("P%02d.audio-%d.m4a", req.LocalPage, req.Plan.Audio.Quality)
		sideFull, sErr := req.deliverablePath(rel)
		if sErr != nil {
			return "", sErr
		}
		rawHighRel := m.dashTempRel(req, fmt.Sprintf("P%02d.audio-%d.raw.m4s", req.LocalPage, req.Plan.Audio.Quality))
		rawHighPath := filepath.Join(req.WorkDir, rawHighRel)
		hasRawHigh := false

		if !req.Staged && req.LiveMeta != nil && mediaIsValid(*req.LiveMeta, rel) {
			if needs, nErr := NeedsAudioM4SDefragment(sideFull); nErr == nil && needs {
				if defragSum, dErr := DefragmentAudioM4SContext(ctx, sideFull, sideFull); dErr == nil {
					for i := range req.LiveMeta.Media {
						if req.LiveMeta.Media[i].Path == rel {
							req.LiveMeta.Media[i].Bytes = defragSum.FileBytes
							req.LiveMeta.Media[i].SHA256 = defragSum.SHA256
							break
						}
					}
				} else if isStorageError(dErr) || ctx.Err() != nil {
					return "", dErr
				}
			}
			for _, mf := range req.LiveMeta.Media {
				if mf.Path == rel {
					res.PartAudio.SavedAs = rel
					res.NewMedia = append(res.NewMedia, mf)
					break
				}
			}
		} else {
			if !req.Staged {
				if err := m.claimTaskFile(req.DownloadTask, req.WorkDir, rel, sideFull); err != nil {
					return "", err
				}
				m.setFileProgress(req.DownloadTask, "audio", rel, "downloading", 0, 0, 0)
			}
			rawN, rawHash, err := m.downloadStreamWithRefresh(ctx, req.Plan.Audio.URLs, rawHighPath, req.DownloadTask, refresher.audioURLsFor(ctx, *req.Plan.Audio))
			if err != nil {
				if req.AllowHighFallback && req.Plan.FallbackAudio != nil && shouldFallbackBilibiliAudio(ctx, rawHighPath, err) {
					_ = os.Remove(rawHighPath)
					_ = os.Remove(rawHighPath + ".part")
					if !req.Staged {
						_ = os.Remove(sideFull + ".part")
						m.removeTempTaskProgress(req.DownloadTask, rawHighRel)
						m.removeTempTaskProgress(req.DownloadTask, rel)
					}
					m.logf("INFO", "download audio fallback: site=bilibili task=%s page=P%02d from_audio=%d to_audio=%d",
						taskLogID(req.logTask()), req.logPage(), req.Plan.Audio.Quality, req.Plan.FallbackAudio.Quality)
					isHigh = false
					mainAudio = req.Plan.FallbackAudio
					res.PartAudio = library.PartAudioInfo{Quality: req.Plan.FallbackAudio.Quality, Name: req.Plan.FallbackAudio.Name, SavedAs: req.MP4Rel}
				} else {
					if req.Staged {
						_ = os.Remove(rawHighPath)
					} else if isSiblingTaskFileOwnedError(err) {
						m.removeTempTaskProgress(req.DownloadTask, rawHighRel)
					} else if req.HasProtectedLocal && !isPauseOrStopDownloadError(ctx, err) && !isStorageError(err) && taskOwnsRel(req.DownloadTask, req.WorkDir, rawHighRel) {
						m.removeProtectedTempFile(req.DownloadTask, req.WorkDir, rawHighRel)
						m.removeTempTaskProgress(req.DownloadTask, rel)
					} else {
						if !isStorageError(err) && taskOwnsRel(req.DownloadTask, req.WorkDir, rawHighRel) {
							_ = os.Remove(rawHighPath)
						}
						m.markVideoDownloadInterrupted(ctx, req.DownloadTask, "audio", rel, err)
					}
					return "", err
				}
			} else {
				if !req.Staged {
					m.setFileProgress(req.DownloadTask, "audio", rel, "verifying", rawN, rawN, 0)
				}
				sideSummary, dErr := DefragmentAudioM4SContext(ctx, rawHighPath, sideFull)
				if dErr != nil {
					_ = os.Remove(rawHighPath)
					_ = os.Remove(sideFull)
					if !req.Staged {
						m.setFileProgress(req.DownloadTask, "audio", rel, "failed", 0, 0, 0)
					}
					return "", dErr
				}
				hasRawHigh = true
				res.PartAudio.SavedAs = rel
				res.NewMedia = append(res.NewMedia, library.MediaFile{Role: "audio", Path: rel, Bytes: sideSummary.FileBytes, SHA256: sideSummary.SHA256})
				if !req.Staged {
					m.setFileProgress(req.DownloadTask, "audio", rel, "completed", sideSummary.FileBytes, sideSummary.FileBytes, 0)
					if !req.HasProtectedLocal && req.LiveMeta != nil {
						req.LiveMeta.Media = mergeMediaFiles(req.LiveMeta.Media, res.NewMedia)
					} else {
						req.Tracker.setCreatedHigh(rel)
					}
				}
				if req.Plan.FallbackAudio == nil {
					// Reuse rawHighPath directly as the DASH audio input for MuxDASHFilesContext
					// instead of failing MP4 creation when no standard AAC fallback exists.
					aPath = rawHighPath
					if !req.Staged {
						mf := library.MediaFile{Role: "audio_stream", Path: rawHighRel, Bytes: rawN, SHA256: rawHash}
						res.Intermediate = append(res.Intermediate, mf)
						req.Tracker.addIntermediate(mf)
						if !req.HasProtectedLocal && req.LiveMeta != nil {
							req.LiveMeta.Media = mergeMediaFiles(req.LiveMeta.Media, res.Intermediate)
						}
						if req.LiveMeta != nil {
							clearMissing(req.LiveMeta, fmt.Sprintf("P%02d.audio", req.LocalPage))
						}
					}
				} else {
					_ = os.Remove(rawHighPath)
				}
			}
		}
		if isHigh {
			if req.Plan.FallbackAudio != nil {
				mainAudio = req.Plan.FallbackAudio
			} else if hasRawHigh {
				mainAudio = nil
			} else {
				// Sidecar already existed on disk; download raw DASH stream to mux into MP4.
				mainAudio = req.Plan.Audio
			}
		}
	} else if req.PreserveSidecar {
		// Monotonic protection (Invariant #4): preserve existing verified Hi-Res/Dolby sidecar audio!
		if !req.Staged {
			res.PartAudio = req.PreserveSidecarAudio
		} else {
			sideRel := fmt.Sprintf("P%02d.audio-%d.m4a", req.LocalPage, req.PreserveSidecarAudio.Quality)
			var wantSHA string
			for _, mf := range req.PreserveSidecarMeta.Media {
				if mf.Path == req.PreserveSidecarAudio.SavedAs {
					wantSHA = mf.SHA256
					break
				}
			}
			if sn, ssha, cErr := copyVerifiedFileToStageFromDstRel(req.PreserveSidecarDir, req.PreserveSidecarAudio.SavedAs, wantSHA, req.WorkDir, sideRel); cErr == nil {
				if sideStaged, pErr := stagedFullPath(req.WorkDir, sideRel); pErr == nil {
					if needs, nErr := NeedsAudioM4SDefragment(sideStaged); nErr == nil && needs {
						if defragSum, dErr := DefragmentAudioM4SContext(ctx, sideStaged, sideStaged); dErr == nil {
							sn, ssha = defragSum.FileBytes, defragSum.SHA256
						}
					}
				}
				res.PartAudio = library.PartAudioInfo{Quality: req.PreserveSidecarAudio.Quality, Name: req.PreserveSidecarAudio.Name, SavedAs: sideRel}
				res.NewMedia = append(res.NewMedia, library.MediaFile{Role: "audio", Path: sideRel, Bytes: sn, SHA256: ssha})
			}
		}
	}

	if mainAudio == nil {
		return aPath, nil
	}

	audioFloor := 0
	strictAudioFloor := false
	if !req.Staged && req.Upgrade && !isHigh && req.OldAudioQuality > 0 {
		audioFloor = site.BilibiliEffectiveAudioFloor(req.OldAudioQuality, req.PlayOpts, req.Plan.Available)
		if !req.VideoUpgraded {
			strictAudioFloor = true
		}
	}
	audioCandidates := buildBilibiliAudioCandidates(*mainAudio, req.Plan.FallbackAudios, audioFloor, strictAudioFloor)
	var (
		chosenAudio     site.SelectedAudioStream
		chosenAudioRel  string
		aN              int64
		aHash           string
		firstAudioErr   error
		lastAudioErr    error
		lastAudioRel    string
		audioDownloaded bool
	)
	for idx, cand := range audioCandidates {
		legacyA := fmt.Sprintf("P%02d.audio-%d.m4s", req.LocalPage, cand.Quality)
		rel := m.dashTempRel(req, legacyA)
		if !req.Staged {
			m.adoptLegacyName(req.DownloadTask, req.WorkDir, legacyA, rel)
		}
		candPath := filepath.Join(req.WorkDir, rel)
		if !req.Staged {
			m.setFileProgress(req.DownloadTask, "audio_stream", rel, "downloading", 0, 0, 0)
		}
		gotN, gotHash, aErr := m.downloadStreamWithRefresh(ctx, cand.URLs, candPath, req.DownloadTask, refresher.audioURLsFor(ctx, cand))
		if aErr == nil {
			chosenAudio = cand
			chosenAudioRel = rel
			aPath = candPath
			aN = gotN
			aHash = gotHash
			audioDownloaded = true
			break
		}
		if firstAudioErr == nil {
			firstAudioErr = aErr
		}
		lastAudioErr = aErr
		lastAudioRel = rel
		if idx+1 >= len(audioCandidates) || !shouldFallbackBilibiliAudio(ctx, candPath, aErr) {
			break
		}
		nextCand := audioCandidates[idx+1]
		_ = os.Remove(candPath + ".part")
		if !req.Staged {
			m.removeTempTaskProgress(req.DownloadTask, rel)
		}
		m.logf("INFO", "download audio fallback: site=bilibili task=%s page=P%02d from_audio=%d to_audio=%d",
			taskLogID(req.logTask()), req.logPage(), cand.Quality, nextCand.Quality)
	}
	if !audioDownloaded {
		retErr := selectBilibiliVideoFallbackError(firstAudioErr, lastAudioErr)
		if !req.Staged {
			if isSiblingTaskFileOwnedError(retErr) {
				m.removeTempTaskProgress(req.DownloadTask, lastAudioRel)
			} else if req.HasProtectedLocal && !isPauseOrStopDownloadError(ctx, retErr) && !isStorageError(retErr) && isTempStagingPath(lastAudioRel) && taskOwnsRel(req.DownloadTask, req.WorkDir, lastAudioRel) {
				m.removeProtectedTempFile(req.DownloadTask, req.WorkDir, lastAudioRel)
			} else {
				m.markVideoDownloadInterrupted(ctx, req.DownloadTask, "audio_stream", lastAudioRel, retErr)
			}
		}
		return "", retErr
	}
	if !isHigh && res.PartAudio.SavedAs == req.MP4Rel {
		res.PartAudio.Quality = chosenAudio.Quality
		res.PartAudio.Name = chosenAudio.Name
	}
	if !req.Staged {
		mf := library.MediaFile{Role: "audio_stream", Path: chosenAudioRel, Bytes: aN, SHA256: aHash}
		res.Intermediate = append(res.Intermediate, mf)
		req.Tracker.addIntermediate(mf)
		if !req.HasProtectedLocal && req.LiveMeta != nil {
			req.LiveMeta.Media = mergeMediaFiles(req.LiveMeta.Media, res.Intermediate)
		}
		if req.LiveMeta != nil {
			clearMissing(req.LiveMeta, fmt.Sprintf("P%02d.audio", req.LocalPage))
		}
	}
	return aPath, nil
}

func (m *Manager) downloadBilibiliDurlMP4(
	ctx context.Context,
	req bilibiliPartMediaRequest,
	refresher *bilibiliPartRefresher,
	res *bilibiliPartMediaResult,
) error {
	stageRel := req.MP4Rel + stageSuffix
	stagePath := req.MP4Target + stageSuffix
	if !req.Staged {
		m.setFileProgress(req.DownloadTask, "video", req.MP4Rel, "downloading", 0, 0, 0)
	}
	if _, _, err := m.downloadStreamWithRefresh(ctx, req.Plan.Video.URLs, stagePath, req.DownloadTask, refresher.videoURLsFor(ctx, req.Plan.Video)); err != nil {
		if !req.Staged {
			if isSiblingTaskFileOwnedError(err) {
				m.removeTempTaskProgress(req.DownloadTask, stageRel)
				return err
			}
			if req.HasProtectedLocal && !isPauseOrStopDownloadError(ctx, err) && !isStorageError(err) && taskOwnsRel(req.DownloadTask, req.WorkDir, stageRel) {
				m.removeProtectedTempFile(req.DownloadTask, req.WorkDir, stageRel)
				return err
			}
			if ctx.Err() == nil && !fileOrPartExists(stagePath) {
				m.removeTempTaskProgress(req.DownloadTask, stageRel)
			}
			m.markVideoDownloadInterrupted(ctx, req.DownloadTask, "video", req.MP4Rel, err)
		}
		return err
	}
	if !req.Staged {
		m.setFileProgress(req.DownloadTask, "video", req.MP4Rel, "verifying", 0, 0, 0)
	}
	summary, err := EnsureSingleMP4Context(ctx, stagePath, float64(req.Duration))
	if err != nil {
		if req.Staged {
			_ = os.Remove(stagePath)
		} else if ctx.Err() == nil {
			_ = os.Remove(stagePath)
			m.removeTempTaskProgress(req.DownloadTask, stageRel)
			m.setFileProgress(req.DownloadTask, "video", req.MP4Rel, "failed", 0, 0, 0)
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		if req.Staged {
			_ = os.Remove(stagePath)
		}
		return err
	}
	if req.Staged {
		if err := os.Rename(stagePath, req.MP4Target); err != nil {
			_ = os.Remove(stagePath)
			return err
		}
		res.ReadyPath = req.MP4Target
	} else {
		req.Tracker.setStageRel(stageRel)
		res.ReadyPath = stagePath
		res.StageRelToClean = stageRel
	}
	res.Summary = summary
	return nil
}

func (m *Manager) removeProtectedTempFile(t *Task, itemDir, rel string) {
	if strings.TrimSpace(rel) == "" {
		return
	}
	if full, err := library.ResolveItemPath(itemDir, rel); err == nil {
		_ = os.Remove(full)
		_ = os.Remove(full + storage.TempSuffix)
	}
	m.removeTempTaskProgress(t, rel)
}

// dashTempRel keeps untracked remnants intact. The alternative survives restarts
// and goes through the same claimTaskFile checks before writing.
func (m *Manager) dashTempRel(req bilibiliPartMediaRequest, legacy string) string {
	rel := storage.TempPrefix + legacy
	t := req.DownloadTask
	if req.Staged || !req.RecoveringPartial || req.Upgrade || t == nil || t.TaskID == "" || taskOwnsRel(t, req.WorkDir, rel) {
		return rel
	}
	id := sha256.Sum256([]byte(t.TaskID))
	alternate := fmt.Sprintf("%s-%x.m4s", strings.TrimSuffix(rel, ".m4s"), id[:8])
	if taskOwnsRel(t, req.WorkDir, alternate) {
		return alternate
	}
	for _, name := range []string{rel, rel + ".part"} {
		info, err := os.Lstat(filepath.Join(req.WorkDir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return rel
		}
		if _, owned, err := m.findSiblingTaskOwningFile(t, req.WorkDir, rel, ""); err != nil || owned {
			return rel
		}
		return alternate
	}
	return rel
}

func taskOwnsRel(t *Task, itemDir, rel string) bool {
	return t.fileLedger().ownsRel(itemDir, rel)
}

func hasNonEmptyPartFile(finalPath string) bool {
	info, err := os.Stat(finalPath + ".part")
	return err == nil && !info.IsDir() && info.Size() > 0
}

func shortDASHVideo(err error, duration int) bool {
	var mismatch *MP4ValidationError
	want := float64(duration)
	return duration > 0 && errors.As(err, &mismatch) && mismatch.audioSec > 0 &&
		mismatch.videoSec < want-durationTolerance(want) && durationMismatch(mismatch.audioSec, want) == ""
}

// Missing codecid must not make distinct codecs share one resumable file.
// Keep the source descriptors intact for matching refreshed URLs.
func streamCodecID(stream site.SelectedVideoStream) int {
	if stream.CodecID == 0 {
		return bilibiliCodecIDFromCodec(stream.Codecs)
	}
	return stream.CodecID
}

func nextVideoCodec(plan site.PlayPlan, current int) (site.SelectedVideoStream, []site.SelectedVideoStream, bool) {
	previous := plan.Video
	for i, candidate := range plan.FallbackVideos {
		if streamCodecID(previous) == current && candidate.Quality == plan.Video.Quality {
			return candidate, plan.FallbackVideos[i+1:], true
		}
		previous = candidate
	}
	return site.SelectedVideoStream{}, nil, false
}

func shouldFallbackBilibiliVideoCodec(ctx context.Context, finalPath string, err error) bool {
	if err == nil || ctx.Err() != nil || isStopError(err) || isStorageError(err) || isSiblingTaskFileOwnedError(err) {
		return false
	}
	if hasNonEmptyPartFile(finalPath) {
		return false
	}
	switch classifyDownloadError(err) {
	case site.ErrKindNetwork, site.ErrKindUnavailable, site.ErrKindForbidden:
		return true
	default:
		return false
	}
}

func shouldFallbackBilibiliAudio(ctx context.Context, finalPath string, err error) bool {
	if err == nil || ctx.Err() != nil || isStopError(err) || isStorageError(err) || isSiblingTaskFileOwnedError(err) {
		return false
	}
	if hasNonEmptyPartFile(finalPath) {
		return false
	}
	if isRedirectBlockedUnavailable(err) {
		return true
	}
	var redirErr *redirectBlockedError
	if errors.As(err, &redirErr) {
		return true
	}
	return classifyDownloadError(err) == site.ErrKindUnavailable
}

func buildBilibiliAudioCandidates(primary site.SelectedAudioStream, fallbacks []site.SelectedAudioStream, audioFloor int, strictFloor bool) []site.SelectedAudioStream {
	out := make([]site.SelectedAudioStream, 0, 1+len(fallbacks))
	seen := make(map[int]bool, 1+len(fallbacks))
	out = append(out, primary)
	seen[primary.Quality] = true
	floorRank := audioRank(audioFloor)
	for _, fb := range fallbacks {
		if len(fb.URLs) == 0 || seen[fb.Quality] {
			continue
		}
		if floorRank > 0 {
			r := audioRank(fb.Quality)
			if r < floorRank || (strictFloor && r == floorRank) {
				continue
			}
		}
		seen[fb.Quality] = true
		out = append(out, fb)
	}
	return out
}

func selectBilibiliVideoFallbackError(firstErr, lastErr error) error {
	if lastErr == nil {
		return firstErr
	}
	if isStopError(lastErr) || isStorageError(lastErr) || isSiblingTaskFileOwnedError(lastErr) {
		return lastErr
	}
	var firstNetPause *networkPauseError
	if firstErr != nil && errors.As(firstErr, &firstNetPause) && classifyDownloadError(lastErr) == site.ErrKindUnavailable {
		return firstErr
	}
	return lastErr
}

// backfillBilibiliPartVideoFromSummary populates missing PartVideoInfo fields
// (common on Bilibili durl fallback or bandwidth-omitted streams) from the
// verified local MP4 MuxTrackSummary while preserving non-empty DASH metadata.
func backfillBilibiliPartVideoFromSummary(v *library.PartVideoInfo, summary MuxTrackSummary, isDurl bool) {
	if v == nil {
		return
	}
	if v.Width <= 0 && summary.Width > 0 {
		v.Width = summary.Width
	}
	if v.Height <= 0 && summary.Height > 0 {
		v.Height = summary.Height
	}
	if strings.TrimSpace(v.FrameRate) == "" && summary.FPS > 0 {
		v.FrameRate = strconv.Itoa(summary.FPS)
	}
	if v.Bitrate <= 0 && summary.Bitrate > 0 {
		v.Bitrate = summary.Bitrate
	}
	rawCodec := summaryRawVideoCodec(summary)
	if rawCodec != "" && (strings.TrimSpace(v.Codecs) == "" || (isDurl && !strings.HasPrefix(strings.ToLower(strings.TrimSpace(v.Codecs)), strings.ToLower(rawCodec)))) {
		v.Codecs = rawCodec
		if id := bilibiliCodecIDFromCodec(rawCodec); id > 0 {
			v.CodecID = id
		}
	} else if v.CodecID == 0 {
		if id := bilibiliCodecIDFromCodec(firstNonEmptyStr(rawCodec, v.Codecs)); id > 0 {
			v.CodecID = id
		}
	}
}

func summaryRawVideoCodec(s MuxTrackSummary) string {
	for i, h := range s.Handlers {
		if h == "vide" && i < len(s.Codecs) {
			if c := strings.TrimSpace(s.Codecs[i]); c != "" {
				return c
			}
		}
	}
	return ""
}

func bilibiliCodecIDFromCodec(codec string) int {
	c := strings.ToLower(strings.TrimSpace(codec))
	switch {
	case strings.HasPrefix(c, "avc"), c == "h264":
		return 7
	case strings.HasPrefix(c, "hvc"), strings.HasPrefix(c, "hev"), strings.HasPrefix(c, "dvh"), c == "hevc", c == "h265":
		return 12
	case strings.HasPrefix(c, "av01"), c == "av1":
		return 13
	default:
		return 0
	}
}
