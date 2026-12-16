package download

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"trace.invalid/trace/internal/hlsremux"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

const (
	defaultHLSVODMaxPlaylistBytes   int64  = 4 << 20  // 4 MiB (supports 10h+ replays)
	defaultHLSVODMaxInitBytes       int64  = 4 << 20  // 4 MiB
	defaultHLSVODMaxSegmentBytes    int64  = 64 << 20 // 64 MiB per segment
	defaultHLSVODMaxSegments        int    = 10_000
	defaultHLSVODSegmentAttempts    int    = 4
	defaultHLSVODMaxRefreshes       int    = 3
	defaultHLSVODReadIdleTimeout           = 30 * time.Second
	defaultHLSVODSegmentTimeout            = 3 * time.Minute
	defaultHLSVODPlaylistTimeout           = 30 * time.Second
	defaultHLSVODProgressInterval          = 1 * time.Second
	defaultHLSVODCheckpointInterval        = 2 * time.Second
	defaultHLSVODCheckpointMaxSegs  int    = 4
	defaultHLSVODMinFreeBytes       uint64 = 64 << 20 // 64 MiB safety floor
	defaultHLSVODFinalizeMargin     uint64 = 16 << 20 // 16 MiB headroom above 1.1x part size
	hlsVODCheckpointVersion         int    = 1
	hlsCachedGear                   string = "hls"
)

func isLocalVideoCachedFromHLS(dv *library.DouyinVideoInfo) bool {
	return dv != nil && strings.EqualFold(strings.TrimSpace(dv.Gear), hlsCachedGear)
}

func isHLSUnsupportedForPartial(err error) bool {
	if err == nil {
		return false
	}
	if IsEncryptedMedia(err) || hlsremux.IsEncrypted(err) || hlsremux.IsUnsupported(err) {
		return true
	}
	var se *site.Error
	return errors.As(err, &se) && se.Unsupported
}

func hlsUnsupportedReason(err error, fallback string) string {
	if err == nil {
		return fallback
	}
	var se *site.Error
	if errors.As(err, &se) && strings.TrimSpace(se.Message) != "" {
		return strings.TrimSpace(se.Message)
	}
	return firstNonEmptyStr(err.Error(), fallback)
}

func hlsQualityLabel(summary MuxTrackSummary) string {
	shortEdge := summary.Width
	if summary.Height > 0 && (shortEdge <= 0 || summary.Height < shortEdge) {
		shortEdge = summary.Height
	}
	switch {
	case shortEdge >= 2160:
		return "4K"
	case shortEdge >= 1440:
		return "2K"
	case shortEdge >= 1080:
		return "1080P"
	case shortEdge >= 720:
		return "720P"
	case shortEdge >= 480:
		return "480P"
	case shortEdge > 0:
		return fmt.Sprintf("%dP", shortEdge)
	default:
		return "HLS"
	}
}

// HLSVODOptions configures a pure-Go HLS VOD download into a finalized
// progressive moov-before-mdat MP4 file at FinalPath.
type HLSVODOptions struct {
	Transport           site.MediaTransportSpec
	PlaylistURLs        []string
	FinalPath           string
	ProgressPath        string  // optional logical task progress path (defaults to relative FinalPath)
	Role                string  // task progress role (defaults to "video")
	ExpectedDurationSec float64 // optional post metadata duration (secondary cross-check)
	Task                *Task
	RefreshURLs         func() ([]string, error)

	// Optional test/caller bounds overrides (0 = production default).
	MaxPlaylistBytes int64
	MaxSegments      int
	MaxSegmentBytes  int64
	MaxRefreshes     int
	ReadIdleTimeout  time.Duration
	SegmentTimeout   time.Duration
	ProgressInterval time.Duration
	FreeDiskBytesFn  func(dir string) (uint64, error)
}

func (o HLSVODOptions) withDefaults() HLSVODOptions {
	if strings.TrimSpace(o.Role) == "" {
		o.Role = "video"
	}
	if o.MaxPlaylistBytes <= 0 {
		o.MaxPlaylistBytes = defaultHLSVODMaxPlaylistBytes
	}
	if o.MaxSegments <= 0 {
		o.MaxSegments = defaultHLSVODMaxSegments
	}
	if o.MaxSegmentBytes <= 0 {
		o.MaxSegmentBytes = defaultHLSVODMaxSegmentBytes
	}
	if o.MaxRefreshes <= 0 {
		o.MaxRefreshes = defaultHLSVODMaxRefreshes
	}
	if o.ReadIdleTimeout <= 0 {
		o.ReadIdleTimeout = defaultHLSVODReadIdleTimeout
	}
	if o.SegmentTimeout <= 0 {
		o.SegmentTimeout = defaultHLSVODSegmentTimeout
	}
	if o.ProgressInterval <= 0 {
		o.ProgressInterval = defaultHLSVODProgressInterval
	}
	if o.FreeDiskBytesFn == nil {
		o.FreeDiskBytesFn = getFreeDiskBytesForHLS
	}
	return o
}

// hlsVODCheckpoint is persisted atomically to .trace-<base>.hls.state after
// each committed segment boundary so paused or interrupted downloads resume
// without restarting from segment 0. Contains ZERO URLs, hostnames, or query strings.
type hlsVODCheckpoint struct {
	Version           int                    `json:"version"`
	Mode              string                 `json:"mode"` // "ts" or "fmp4"
	CompletedSegments int                    `json:"completedSegments"`
	LastMediaSeq      int64                  `json:"lastMediaSeq"`
	TotalSegments     int                    `json:"totalSegments"`
	PlaylistDurSec    float64                `json:"playlistDurSec"`
	CommittedBytes    int64                  `json:"committedBytes"`
	TotalBytesFetched int64                  `json:"totalBytesFetched"`
	TSState           *hlsremux.TSDemuxState `json:"tsState,omitempty"`
	FMP4Init          *hlsremux.FMP4InitInfo `json:"fmp4Init,omitempty"`
	FMP4TrackEndDTS   map[uint32]uint64      `json:"fmp4TrackEndDts,omitempty"`
	FMP4TrackOffset   map[uint32]int64       `json:"fmp4TrackOffsetDts,omitempty"`
	FMP4NextSeq       uint32                 `json:"fmp4NextSeq,omitempty"`
}

var errHLSRefreshExhausted = errors.New("hls url refresh exhausted")

type hlsRefreshableHTTPError struct {
	site   site.ID
	status int
}

func (e *hlsRefreshableHTTPError) Error() string {
	return fmt.Sprintf("HLS 媒体请求返回 HTTP %d（可能已过期）", e.status)
}

func (e *hlsRefreshableHTTPError) Unwrap() error {
	kind := site.ErrKindUnavailable
	if e.status == http.StatusUnauthorized {
		kind = site.ErrKindAuthRequired
	}
	return &site.Error{
		Site:       e.site,
		Kind:       kind,
		HTTPStatus: e.status,
		Message:    e.Error(),
	}
}

func isHLSRefreshableHTTP(err error) bool {
	var target *hlsRefreshableHTTPError
	return errors.As(err, &target)
}

type resolvedHLSVOD struct {
	videoPlaylist    hlsremux.Playlist
	audioPlaylist    *hlsremux.Playlist
	selectedVariant  int
	variantWidth     int
	variantHeight    int
	variantBandwidth int64
}

type hlsTempPaths struct {
	videoPart  string
	videoState string
	audioPart  string
	audioState string
}

func hlsVODTempPaths(finalPath string) hlsTempPaths {
	dir := filepath.Dir(finalPath)
	base := filepath.Base(finalPath)
	return hlsTempPaths{
		videoPart:  filepath.Join(dir, storage.TempPrefix+base+".hls.part"),
		videoState: filepath.Join(dir, storage.TempPrefix+base+".hls.state"),
		audioPart:  filepath.Join(dir, storage.TempPrefix+base+".hls-audio.part"),
		audioState: filepath.Join(dir, storage.TempPrefix+base+".hls-audio.state"),
	}
}

func (p hlsTempPaths) removeAll() {
	for _, path := range []string{p.videoPart, p.videoState, p.audioPart, p.audioState} {
		if path != "" {
			_ = os.Remove(path)
		}
	}
}

func shouldCleanHLSTempsOnError(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if isHLSRefreshableHTTP(err) {
		return false
	}
	var np *networkPauseError
	if errors.As(err, &np) {
		return false
	}
	switch site.KindOf(err) {
	case site.ErrKindRateLimited, site.ErrKindRiskControl, site.ErrKindBackoff, site.ErrKindQuota, site.ErrKindStorage, site.ErrKindAuthRequired:
		return false
	}
	if isStorageError(err) {
		return false
	}
	return true
}

// DownloadHLSVOD downloads an HLS VOD playlist (MPEG-TS or fMP4, direct media
// or multivariant master with optional separate audio rendition) strictly via
// opts.Transport, demuxes/appends into a disk-backed fMP4 temp file with
// segment-level checkpoint resume and 401/403/410 re-sign refresh, finalizes
// to a progressive moov-before-mdat MP4, and validates structure & duration
// (DEC-060) before atomically placing opts.FinalPath.
func (m *Manager) DownloadHLSVOD(ctx context.Context, opts HLSVODOptions) (summary MuxTrackSummary, retErr error) {
	if ctx == nil {
		ctx = context.Background()
	}
	opts = opts.withDefaults()
	if strings.TrimSpace(opts.FinalPath) == "" {
		return MuxTrackSummary{}, &site.Error{Site: opts.Transport.Site, Kind: site.ErrKindBadRequest, Message: "HLS 输出路径为空"}
	}
	if len(opts.PlaylistURLs) == 0 {
		return MuxTrackSummary{}, &site.Error{Site: opts.Transport.Site, Kind: site.ErrKindUnavailable, Message: "没有可用的 HLS 分段流地址"}
	}
	if err := ctx.Err(); err != nil {
		return MuxTrackSummary{}, err
	}

	temps := hlsVODTempPaths(opts.FinalPath)
	relFinal := strings.TrimSpace(opts.ProgressPath)
	if relFinal == "" {
		relFinal = hlsTaskRelPath(opts.Task, opts.FinalPath)
	}

	refreshCount := 0
	currentURLs := append([]string(nil), opts.PlaylistURLs...)
	refreshAndResolve := func(preferredVariant int) (resolvedHLSVOD, error) {
		if opts.RefreshURLs == nil || refreshCount >= opts.MaxRefreshes {
			return resolvedHLSVOD{}, errHLSRefreshExhausted
		}
		refreshCount++
		fresh, err := opts.RefreshURLs()
		if err != nil {
			return resolvedHLSVOD{}, err
		}
		if len(fresh) == 0 {
			return resolvedHLSVOD{}, &site.Error{
				Site:    opts.Transport.Site,
				Kind:    site.ErrKindUnavailable,
				Message: "刷新后未获得可用的 HLS 分段流地址",
			}
		}
		currentURLs = append([]string(nil), fresh...)
		return m.resolveHLSVODStream(ctx, opts, currentURLs, preferredVariant)
	}

	resolved, err := m.resolveHLSVODStream(ctx, opts, currentURLs, -1)
	if err != nil && isHLSRefreshableHTTP(err) && opts.RefreshURLs != nil && refreshCount < opts.MaxRefreshes {
		refreshed, rErr := refreshAndResolve(-1)
		if rErr != nil {
			return MuxTrackSummary{}, rErr
		}
		resolved = refreshed
		err = nil
	}
	if err != nil {
		return MuxTrackSummary{}, err
	}

	hasSeparateAudio := resolved.audioPlaylist != nil && len(resolved.audioPlaylist.Segments) > 0

	// Check free disk space and claim final + temp ownership AFTER URL & playlist
	// validation succeeds so rejected playlists never create files or mutate task rows.
	if err := checkHLSDiskFloor(opts, filepath.Dir(opts.FinalPath), defaultHLSVODMinFreeBytes); err != nil {
		return MuxTrackSummary{}, err
	}
	if opts.Task != nil {
		initialPhase := formatHLSSegmentPhase(hasSeparateAudio, false, 0, len(resolved.videoPlaylist.Segments))
		var initEst int64
		if resolved.variantBandwidth > 0 {
			if dur := resolved.videoPlaylist.TotalDurationSec(); dur > 0 {
				initEst = int64(float64(resolved.variantBandwidth) / 8.0 * dur)
			}
		}
		m.publishHLSTaskProgress(opts.Task, opts.Role, relFinal, "downloading", 0, initEst, 0, initialPhase, false)
	}
	if err := m.claimHLSTaskFiles(opts.Task, opts.FinalPath, opts.Role, temps, hasSeparateAudio); err != nil {
		return MuxTrackSummary{}, err
	}
	if err := os.MkdirAll(filepath.Dir(opts.FinalPath), 0o700); err != nil {
		return MuxTrackSummary{}, err
	}
	defer func() {
		if retErr == nil || shouldCleanHLSTempsOnError(retErr) {
			temps.removeAll()
		}
	}()

	videoStream := hlsStreamJob{
		opts:             opts,
		partPath:         temps.videoPart,
		statePath:        temps.videoState,
		relFinal:         relFinal,
		playlist:         resolved.videoPlaylist,
		audioOnly:        false,
		hasSeparateAudio: hasSeparateAudio,
		variantBandwidth: resolved.variantBandwidth,
		trackLabel:       "video",
		variantIndex:     resolved.selectedVariant,
		refreshPlaylist: func() (hlsremux.Playlist, error) {
			refreshed, rErr := refreshAndResolve(resolved.selectedVariant)
			if rErr != nil {
				return hlsremux.Playlist{}, rErr
			}
			resolved = refreshed
			return refreshed.videoPlaylist, nil
		},
	}
	videoRes, err := m.downloadHLSStreamToFMP4(ctx, videoStream)
	if err != nil {
		return MuxTrackSummary{}, err
	}

	var audioRes hlsStreamResult
	if hasSeparateAudio {
		audioStream := hlsStreamJob{
			opts:             opts,
			partPath:         temps.audioPart,
			statePath:        temps.audioState,
			relFinal:         relFinal,
			playlist:         *resolved.audioPlaylist,
			audioOnly:        true,
			hasSeparateAudio: true,
			baseFetched:      videoRes.totalFetched,
			trackLabel:       "audio",
			variantIndex:     resolved.selectedVariant,
			refreshPlaylist: func() (hlsremux.Playlist, error) {
				refreshed, rErr := refreshAndResolve(resolved.selectedVariant)
				if rErr != nil {
					return hlsremux.Playlist{}, rErr
				}
				resolved = refreshed
				if refreshed.audioPlaylist == nil || len(refreshed.audioPlaylist.Segments) == 0 {
					return hlsremux.Playlist{}, &site.Error{
						Site:    opts.Transport.Site,
						Kind:    site.ErrKindSchemaChanged,
						Message: "刷新后的 HLS 播放列表缺少独立音轨",
					}
				}
				return *refreshed.audioPlaylist, nil
			},
		}
		audioRes, err = m.downloadHLSStreamToFMP4(ctx, audioStream)
		if err != nil {
			return MuxTrackSummary{}, err
		}
	}

	if err := ctx.Err(); err != nil {
		return MuxTrackSummary{}, err
	}

	// Verify sufficient free disk space before creating the finalized MP4 copy.
	var stagedBytes int64
	if fi, sErr := os.Stat(temps.videoPart); sErr == nil {
		stagedBytes += fi.Size()
	}
	if hasSeparateAudio {
		if fi, sErr := os.Stat(temps.audioPart); sErr == nil {
			stagedBytes += fi.Size()
		}
	}
	if stagedBytes > 0 {
		needFree := uint64(stagedBytes)*11/10 + defaultHLSVODFinalizeMargin
		if err := checkHLSDiskFloor(opts, filepath.Dir(opts.FinalPath), needFree); err != nil {
			return MuxTrackSummary{}, err
		}
	}

	totalDownloaded := videoRes.totalFetched + audioRes.totalFetched
	if opts.Task != nil {
		verifyPhase := "合并封装中 (0%)"
		if hasSeparateAudio {
			verifyPhase = "合并音视频中"
		}
		m.publishHLSTaskProgress(opts.Task, opts.Role, relFinal, "verifying", totalDownloaded, totalDownloaded, 0, verifyPhase, true)
	}

	tmpOut, err := os.CreateTemp(filepath.Dir(opts.FinalPath), storage.TempPrefix+"hls-final-*.part")
	if err != nil {
		return MuxTrackSummary{}, err
	}
	tmpOutPath := tmpOut.Name()
	tmpClosed := false
	defer func() {
		if !tmpClosed {
			_ = tmpOut.Close()
		}
		if tmpOutPath != "" {
			_ = os.Remove(tmpOutPath)
		}
	}()

	playlistDurSec := resolved.videoPlaylist.TotalDurationSec()
	if hasSeparateAudio {
		tmpClosed = true
		if err := tmpOut.Close(); err != nil {
			return MuxTrackSummary{}, err
		}
		muxSummary, err := MuxDASHFilesContext(ctx, temps.videoPart, temps.audioPart, tmpOutPath)
		if err != nil {
			return MuxTrackSummary{}, err
		}
		summary = muxSummary
	} else {
		partFile, err := os.Open(temps.videoPart)
		if err != nil {
			return MuxTrackSummary{}, err
		}
		lastFinAt := time.Now()
		var lastFinWritten int64
		finRes, finErr := hlsremux.FinalizeFMP4(ctx, partFile, tmpOut, hlsremux.FinalizeOptions{
			StallTimeout:    2 * time.Minute,
			AllowAudioOnly:  false,
			WriteBufferSize: 4 << 20,
			OnProgress: func(written, total int64) {
				if opts.Task == nil {
					return
				}
				now := time.Now()
				elapsed := now.Sub(lastFinAt)
				if written < total && elapsed < opts.ProgressInterval {
					return
				}
				var speedBps int64
				if elapsed > 0 && written > lastFinWritten {
					speedBps = int64(float64(written-lastFinWritten) / elapsed.Seconds())
				}
				pct := 0
				if total > 0 {
					pct = int(written * 100 / total)
					if pct > 100 {
						pct = 100
					}
				}
				dispBytes := totalDownloaded
				if written > dispBytes {
					dispBytes = written
				}
				dispTotal := dispBytes
				if total > dispTotal {
					dispTotal = total
				}
				m.publishHLSTaskProgress(
					opts.Task, opts.Role, relFinal, "verifying",
					dispBytes, dispTotal, speedBps,
					fmt.Sprintf("合并封装中 (%d%%)", pct), true,
				)
				lastFinAt = time.Now()
				lastFinWritten = written
			},
		})
		_ = partFile.Close()
		if finErr != nil {
			return MuxTrackSummary{}, mapHLSRemuxError(opts.Transport.Site, finErr)
		}
		if err := tmpOut.Sync(); err != nil {
			return MuxTrackSummary{}, err
		}
		tmpClosed = true
		if err := tmpOut.Close(); err != nil {
			return MuxTrackSummary{}, err
		}
		inspected, err := InspectMP4StructureContext(ctx, tmpOutPath)
		if err != nil {
			return MuxTrackSummary{}, err
		}
		if finRes.WrittenBytes != inspected.FileBytes {
			return MuxTrackSummary{}, &MP4ValidationError{
				Reason: fmt.Sprintf("HLS 合并输出长度校验失败（写入 %d，磁盘 %d）", finRes.WrittenBytes, inspected.FileBytes),
			}
		}
		inspected.SHA256 = finRes.SHA256
		summary = inspected
	}

	if err := validateHLSVODFinalSummary(summary, playlistDurSec); err != nil {
		return summary, err
	}
	if opts.ExpectedDurationSec > 0 && summary.DurationSec > 0 {
		diff := math.Abs(summary.DurationSec - opts.ExpectedDurationSec)
		if diff > durationTolerance(opts.ExpectedDurationSec) {
			m.logf("INFO", "download hls duration_meta_diff: site=%s task=%s file=%s actual=%.1fs extinf=%.1fs meta=%.1fs",
				opts.Transport.Site, taskLogID(opts.Task), relFinal, summary.DurationSec, playlistDurSec, opts.ExpectedDurationSec)
		}
	}
	if err := ctx.Err(); err != nil {
		return MuxTrackSummary{}, err
	}
	if err := os.Rename(tmpOutPath, opts.FinalPath); err != nil {
		return MuxTrackSummary{}, err
	}
	tmpOutPath = ""
	temps.removeAll()

	if opts.Task != nil {
		m.publishHLSTaskProgress(opts.Task, opts.Role, relFinal, "completed", summary.FileBytes, summary.FileBytes, 0, "", true)
	}
	return summary, nil
}

// cacheHLSVODMediaFile downloads a single HLS VOD video (or GIF video) into
// itemDir/relPath (supporting swap-stage directories via stagedRelPath),
// validates and finalizes it as a progressive moov-before-mdat MP4, and returns
// the sanitized library.MediaFile (containing zero signed URLs) and probe summary.
func (m *Manager) cacheHLSVODMediaFile(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role string,
	relPath string,
	hlsURLs []string,
	expectedDuration int,
	fallbackW, fallbackH int,
	isGIF bool,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
	markInterrupted bool,
) (*library.MediaFile, MuxTrackSummary, error) {
	inSwapStage := isSwapStageDir(itemDir)
	if !inSwapStage && exists && mediaIsValid(previous, relPath) {
		for _, mf := range previous.Media {
			if mf.Path == relPath {
				if isGIF {
					mf.GIF = true
				}
				m.setFileProgress(t, role, relPath, "completed", mf.Bytes, mf.Bytes, 0)
				cp := mf
				var sum MuxTrackSummary
				if full, rErr := library.ResolveItemPath(previous.ItemDir, relPath); rErr == nil {
					if probed, pErr := InspectMP4StructureContext(ctx, full); pErr == nil {
						sum = probed
					}
				}
				return &cp, sum, nil
			}
		}
	}
	targetRel := relPath
	if inSwapStage {
		targetRel = stagedRelPath(relPath)
	}
	fullPath, err := library.ResolveItemPath(itemDir, targetRel)
	if err != nil {
		return nil, MuxTrackSummary{}, err
	}
	if inSwapStage {
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
			return nil, MuxTrackSummary{}, err
		}
	}
	if t != nil {
		m.publishHLSTaskProgress(t, role, relPath, "downloading", 0, 0, 0, "", false)
	}
	summary, err := m.DownloadHLSVOD(ctx, HLSVODOptions{
		Transport:           transport,
		PlaylistURLs:        hlsURLs,
		FinalPath:           fullPath,
		ProgressPath:        relPath,
		Role:                role,
		ExpectedDurationSec: float64(expectedDuration),
		Task:                t,
		RefreshURLs:         refreshURLs,
	})
	if err != nil {
		if t != nil {
			t.SpeedBps = 0
			t.PhaseHint = ""
			t.fileLedger().syncStageProgressToOwner()
			if markInterrupted {
				m.markVideoDownloadInterrupted(ctx, t, role, relPath, err)
			} else if ctx.Err() == nil {
				m.setFileError(t, role, relPath, classifyDownloadError(err))
			}
		}
		return nil, MuxTrackSummary{}, err
	}
	dur := int(math.Round(summary.DurationSec))
	if dur <= 0 {
		dur = expectedDuration
	}
	w, h := summary.Width, summary.Height
	if w <= 0 {
		w = fallbackW
	}
	if h <= 0 {
		h = fallbackH
	}
	return &library.MediaFile{
		Role:     role,
		Path:     relPath,
		GIF:      isGIF,
		Bytes:    summary.FileBytes,
		SHA256:   summary.SHA256,
		Width:    w,
		Height:   h,
		Duration: dur,
	}, summary, nil
}

func hlsTaskRelPath(t *Task, fullPath string) string {
	if t == nil {
		return filepath.Base(fullPath)
	}
	return taskRelativePath(t, fullPath)
}

func validateHLSVODFinalSummary(summary MuxTrackSummary, playlistDurSec float64) error {
	if !summary.MoovBeforeMdat {
		return &MP4ValidationError{Reason: "HLS 合并后 MP4 布局错误：moov 未位于 mdat 之前或仍包含分片结构"}
	}
	if !hasTrackHandler(summary.Handlers, "vide") || summary.VideoDurSec <= 0 {
		return &MP4ValidationError{Reason: "HLS 合并后 MP4 缺少有效视频轨"}
	}
	if summary.DurationSec <= 0 {
		return &MP4ValidationError{Reason: "HLS 合并后 MP4 总时长为 0"}
	}
	if playlistDurSec > 0 {
		if reason := singleMP4DurationMismatch(summary.DurationSec, playlistDurSec); reason != "" {
			return &MP4ValidationError{Reason: reason}
		}
	}
	if trackLengthsDisagree(summary) {
		return &MP4ValidationError{Reason: formatTrackLengthsDisagreeReason(summary, false)}
	}
	return nil
}

func (m *Manager) claimHLSTaskFiles(t *Task, finalPath, finalRole string, temps hlsTempPaths, includeAudio bool) error {
	if t == nil {
		return nil
	}
	root := t.ItemDir
	if root == "" {
		root = filepath.Dir(finalPath)
	}
	claimOne := func(role, fullPath string) error {
		if fullPath == "" {
			return nil
		}
		rel := hlsTaskRelPath(t, fullPath)
		if err := m.claimTaskFile(t, root, rel, fullPath); err != nil {
			return err
		}
		relID := taskFileIdentity(rel)
		for i := range t.Files {
			if taskFileIdentity(t.Files[i].Path) == relID && t.Files[i].Role == "" {
				t.Files[i].Role = role
			}
		}
		return nil
	}
	if err := claimOne(finalRole, finalPath); err != nil {
		return err
	}
	if err := claimOne("video_stream", temps.videoPart); err != nil {
		return err
	}
	if err := claimOne("video_stream", temps.videoState); err != nil {
		return err
	}
	if includeAudio {
		if err := claimOne("audio_stream", temps.audioPart); err != nil {
			return err
		}
		if err := claimOne("audio_stream", temps.audioState); err != nil {
			return err
		}
	}
	return nil
}

func checkHLSDiskFloor(opts HLSVODOptions, dir string, minBytes uint64) error {
	if opts.FreeDiskBytesFn == nil || minBytes == 0 {
		return nil
	}
	free, err := opts.FreeDiskBytesFn(dir)
	if err != nil {
		// Ignore statfs/GetDiskFreeSpaceEx lookup errors on synthetic/virtual paths;
		// real ENOSPC write failures are still caught and surfaced as storage errors.
		return nil
	}
	if free < minBytes {
		return &site.Error{
			Site:    opts.Transport.Site,
			Kind:    site.ErrKindStorage,
			Message: fmt.Sprintf("磁盘可用空间不足（剩余 %d MiB，需要至少 %d MiB），无法继续 HLS 缓存", free/(1<<20), minBytes/(1<<20)),
		}
	}
	return nil
}

func (m *Manager) resolveHLSVODStream(
	ctx context.Context,
	opts HLSVODOptions,
	candidateURLs []string,
	preferredVariant int,
) (resolvedHLSVOD, error) {
	ordered := m.orderMediaURLsByHealth(opts.Transport.Site, candidateURLs)
	var lastErr error
	for _, rawURL := range ordered {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return resolvedHLSVOD{}, err
		}
		res, err := m.resolveSingleHLSPlaylistURL(ctx, opts, rawURL, preferredVariant, 0)
		if err == nil {
			return res, nil
		}
		lastErr = err
		// Non-candidate fatal errors stop immediately rather than masking them behind fallbacks.
		if isHLSFatalStopError(err) || isHLSRefreshableHTTP(err) {
			return resolvedHLSVOD{}, err
		}
	}
	if lastErr != nil {
		return resolvedHLSVOD{}, lastErr
	}
	return resolvedHLSVOD{}, &site.Error{
		Site:    opts.Transport.Site,
		Kind:    site.ErrKindUnavailable,
		Message: "没有可用的 HLS 分段流地址",
	}
}

func isHLSFatalStopError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if IsEncryptedMedia(err) || hlsremux.IsEncrypted(err) || hlsremux.IsUnsupported(err) {
		return true
	}
	switch site.KindOf(err) {
	case site.ErrKindRiskControl, site.ErrKindRateLimited, site.ErrKindBackoff, site.ErrKindQuota, site.ErrKindStorage:
		return true
	case site.ErrKindBlocked:
		var se *site.Error
		if errors.As(err, &se) && se.Unsupported {
			return true
		}
	}
	return false
}

func (m *Manager) resolveSingleHLSPlaylistURL(
	ctx context.Context,
	opts HLSVODOptions,
	rawURL string,
	preferredVariant int,
	depth int,
) (resolvedHLSVOD, error) {
	if depth > 1 {
		return resolvedHLSVOD{}, &site.Error{
			Site:    opts.Transport.Site,
			Kind:    site.ErrKindSchemaChanged,
			Message: "HLS 主播放列表嵌套层数超过上限",
		}
	}
	body, finalURL, err := m.fetchHLSBytesWithRetry(ctx, opts, rawURL, nil, opts.MaxPlaylistBytes, "playlist", hlsFetchHooks{})
	if err != nil {
		return resolvedHLSVOD{}, err
	}
	parsed := hlsremux.ParseM3U8(string(body), finalURL)
	if err := validateParsedHLSVODCommon(opts.Transport.Site, parsed); err != nil {
		return resolvedHLSVOD{}, err
	}

	if parsed.IsMaster() {
		if depth >= 1 {
			return resolvedHLSVOD{}, &site.Error{
				Site:    opts.Transport.Site,
				Kind:    site.ErrKindSchemaChanged,
				Message: "HLS 子播放列表不应再次嵌套主播放列表",
			}
		}
		variants := parsed.RankedVariants()
		if len(variants) == 0 {
			return resolvedHLSVOD{}, &site.Error{
				Site:    opts.Transport.Site,
				Kind:    site.ErrKindSchemaChanged,
				Message: "HLS 主播放列表缺少可用画质变体",
			}
		}
		tryOrder := make([]int, 0, len(variants))
		if preferredVariant >= 0 && preferredVariant < len(variants) {
			tryOrder = append(tryOrder, preferredVariant)
		}
		for i := range variants {
			if i != preferredVariant {
				tryOrder = append(tryOrder, i)
			}
		}
		var lastErr error
		for _, idx := range tryOrder {
			v := variants[idx]
			sub, sErr := m.resolveSingleHLSPlaylistURL(ctx, opts, v.URI, -1, depth+1)
			if sErr != nil {
				lastErr = sErr
				if isHLSFatalStopError(sErr) || isHLSRefreshableHTTP(sErr) {
					return resolvedHLSVOD{}, sErr
				}
				continue
			}
			sub.selectedVariant = idx
			sub.variantWidth = v.Width
			sub.variantHeight = v.Height
			sub.variantBandwidth = v.Bandwidth

			// Resolve separate #EXT-X-MEDIA:TYPE=AUDIO rendition if referenced by this variant.
			if audioRend, ok := parsed.AudioRenditionFor(v); ok && audioRend.URI != "" {
				audioSub, aErr := m.resolveSingleHLSPlaylistURL(ctx, opts, audioRend.URI, -1, depth+1)
				if aErr != nil {
					return resolvedHLSVOD{}, aErr
				}
				ap := audioSub.videoPlaylist
				sub.audioPlaylist = &ap
			}
			return sub, nil
		}
		return resolvedHLSVOD{}, lastErr
	}

	if err := validateHLSVODMediaPlaylist(opts, parsed); err != nil {
		return resolvedHLSVOD{}, err
	}
	return resolvedHLSVOD{
		videoPlaylist:   parsed,
		selectedVariant: -1,
	}, nil
}

func validateParsedHLSVODCommon(siteID site.ID, p hlsremux.Playlist) error {
	if p.Encrypted {
		return &site.Error{
			Site:        siteID,
			Kind:        site.ErrKindBlocked,
			Unsupported: true,
			Message:     "不支持加密的 HLS 分段流",
		}
	}
	if !p.Valid {
		reason := p.InvalidReason
		if reason == "" {
			reason = "格式无效"
		}
		return &site.Error{
			Site:    siteID,
			Kind:    site.ErrKindSchemaChanged,
			Message: "HLS 播放列表无效：" + reason,
		}
	}
	return nil
}

func validateHLSVODMediaPlaylist(opts HLSVODOptions, p hlsremux.Playlist) error {
	if !p.EndList {
		return &site.Error{
			Site:        opts.Transport.Site,
			Kind:        site.ErrKindBlocked,
			Unsupported: true,
			Message:     "该分段流仍在直播中（缺少结束标记），不支持按点播视频缓存",
		}
	}
	if len(p.Segments) == 0 {
		return &site.Error{
			Site:    opts.Transport.Site,
			Kind:    site.ErrKindSchemaChanged,
			Message: "HLS 播放列表不包含任何媒体分片",
		}
	}
	if len(p.Segments) > opts.MaxSegments {
		return &site.Error{
			Site:    opts.Transport.Site,
			Kind:    site.ErrKindSchemaChanged,
			Message: fmt.Sprintf("HLS 媒体分片数 %d 超过上限 %d", len(p.Segments), opts.MaxSegments),
		}
	}
	return nil
}

type hlsStreamJob struct {
	opts             HLSVODOptions
	partPath         string
	statePath        string
	relFinal         string
	playlist         hlsremux.Playlist
	audioOnly        bool
	hasSeparateAudio bool
	baseFetched      int64
	variantBandwidth int64
	trackLabel       string
	variantIndex     int
	refreshPlaylist  func() (hlsremux.Playlist, error)
}

type hlsStreamResult struct {
	totalFetched int64
	committed    int64
}

type hlsFetchHooks struct {
	onAttemptReset func()
	onChunk        func(delta int64, contentLength int64)
}

func formatHLSSegmentPhase(hasSeparateAudio, audioOnly bool, doneSegs, totalSegs int) string {
	if totalSegs <= 0 {
		return ""
	}
	if doneSegs < 0 {
		doneSegs = 0
	}
	if doneSegs > totalSegs {
		doneSegs = totalSegs
	}
	if hasSeparateAudio {
		if audioOnly {
			return fmt.Sprintf("正在缓存音频 (%d/%d 片)", doneSegs, totalSegs)
		}
		return fmt.Sprintf("正在缓存视频 (%d/%d 片)", doneSegs, totalSegs)
	}
	return fmt.Sprintf("正在缓存 (%d/%d 片)", doneSegs, totalSegs)
}

func (m *Manager) publishHLSTaskProgress(
	t *Task,
	role, relPath, status string,
	downloaded, total, speed int64,
	phaseHint string,
	persist bool,
) {
	if t == nil {
		return
	}
	m.setFileProgress(t, role, relPath, status, downloaded, total, speed)
	recalculateTaskProgress(t)
	if status == "downloading" || status == "verifying" {
		t.SpeedBps = speed
		t.PhaseHint = strings.TrimSpace(phaseHint)
	} else {
		t.SpeedBps = 0
		t.PhaseHint = ""
	}
	t.fileLedger().syncStageProgressToOwner()
	if persist {
		_ = m.saveRunningTaskProgress(*t)
	}
}

func (m *Manager) downloadHLSStreamToFMP4(ctx context.Context, job hlsStreamJob) (res hlsStreamResult, retErr error) {
	playlist := job.playlist
	mode := "ts"
	if playlist.HasInitMap() {
		mode = "fmp4"
	}
	totalSegs := len(playlist.Segments)
	playlistDur := playlist.TotalDurationSec()

	cp, canResume := loadHLSCheckpoint(job.statePath, job.partPath, mode, totalSegs, playlistDur)

	var (
		partFile        *os.File
		err             error
		startIdx        int
		committedBytes  int64
		totalFetched    int64
		tsRemuxer       *hlsremux.TSRemuxer
		fmp4InitInfo    hlsremux.FMP4InitInfo
		fmp4InitWritten bool
		fmp4CurrentMap  string
		fmp4Timeline    hlsremux.FMP4SegmentTimeline
	)

	if canResume {
		partFile, err = os.OpenFile(job.partPath, os.O_RDWR, 0o600)
		if err == nil {
			if truncErr := partFile.Truncate(cp.CommittedBytes); truncErr != nil {
				_ = partFile.Close()
				canResume = false
			} else if _, seekErr := partFile.Seek(cp.CommittedBytes, io.SeekStart); seekErr != nil {
				_ = partFile.Close()
				canResume = false
			}
		} else {
			canResume = false
		}
	}

	if canResume {
		startIdx = cp.CompletedSegments
		committedBytes = cp.CommittedBytes
		totalFetched = cp.TotalBytesFetched
		if mode == "ts" {
			if cp.TSState == nil || !cp.TSState.FMP4.InitWritten {
				_ = partFile.Close()
				canResume = false
			} else {
				tsRemuxer = hlsremux.NewResumedTSRemuxer(partFile, *cp.TSState, hlsremux.FMP4WriterOptions{
					AudioOnly: job.audioOnly,
				})
			}
		} else {
			if cp.FMP4Init == nil || cp.FMP4Init.Fingerprint == "" {
				_ = partFile.Close()
				canResume = false
			} else {
				fmp4InitInfo = *cp.FMP4Init
				fmp4InitWritten = true
				fmp4Timeline = hlsremux.FMP4SegmentTimeline{
					TrackEndDTS:    cloneTrackEndMap(cp.FMP4TrackEndDTS),
					TrackOffsetDTS: cloneTrackOffsetMap(cp.FMP4TrackOffset),
					NextSeq:        cp.FMP4NextSeq,
				}
			}
		}
	}

	if !canResume {
		_ = os.Remove(job.statePath)
		partFile, err = os.OpenFile(job.partPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
		if err != nil {
			return hlsStreamResult{}, err
		}
		startIdx = 0
		committedBytes = 0
		totalFetched = 0
		fmp4InitWritten = false
		fmp4CurrentMap = ""
		fmp4Timeline = hlsremux.FMP4SegmentTimeline{
			TrackEndDTS:    make(map[uint32]uint64),
			TrackOffsetDTS: make(map[uint32]int64),
		}
		if mode == "ts" {
			tsRemuxer = hlsremux.NewTSRemuxer(partFile, hlsremux.FMP4WriterOptions{
				AudioOnly: job.audioOnly,
			})
		}
	}

	partClosed := false
	closePart := func() error {
		if partClosed {
			return nil
		}
		partClosed = true
		return partFile.Close()
	}

	buildCheckpoint := func(completed int, lastSeq int64) hlsVODCheckpoint {
		state := hlsVODCheckpoint{
			Version:           hlsVODCheckpointVersion,
			Mode:              mode,
			CompletedSegments: completed,
			LastMediaSeq:      lastSeq,
			TotalSegments:     totalSegs,
			PlaylistDurSec:    playlistDur,
			CommittedBytes:    committedBytes,
			TotalBytesFetched: totalFetched,
		}
		if mode == "ts" && tsRemuxer != nil {
			tsState := tsRemuxer.State()
			state.CommittedBytes = tsState.FMP4.WrittenBytes
			committedBytes = tsState.FMP4.WrittenBytes
			state.TSState = &tsState
		} else if mode == "fmp4" && fmp4InitWritten {
			initCopy := fmp4InitInfo
			state.FMP4Init = &initCopy
			state.FMP4TrackEndDTS = cloneTrackEndMap(fmp4Timeline.TrackEndDTS)
			state.FMP4TrackOffset = cloneTrackOffsetMap(fmp4Timeline.TrackOffsetDTS)
			state.FMP4NextSeq = fmp4Timeline.NextSeq
		}
		return state
	}

	lastCheckpointedSeg := startIdx
	lastCheckpointedBytes := committedBytes
	var pendingCP *hlsVODCheckpoint
	lastCheckpointAt := time.Now()
	writeCheckpoint := func(cp hlsVODCheckpoint) error {
		if err := storage.WriteJSONAtomic(job.statePath, cp, 0o600); err != nil {
			return err
		}
		lastCheckpointedSeg = cp.CompletedSegments
		lastCheckpointedBytes = cp.CommittedBytes
		lastCheckpointAt = time.Now()
		pendingCP = nil
		return nil
	}
	defer func() {
		// Flush only the clean committed boundary snapshot captured after the last
		// fully committed segment; never re-read tsRemuxer.State() on an error/cancel
		// exit because a mid-FeedSegment abort can leave dirty partial GOP state.
		if retErr != nil && pendingCP != nil && !shouldCleanHLSTempsOnError(retErr) {
			_ = writeCheckpoint(*pendingCP)
		}
		if !partClosed {
			_ = partFile.Close()
		}
	}()

	fetchWithRefresh := func(segIdx int, targetURI string, br *hlsremux.ByteRange, maxBytes int64, isInit bool, hooks hlsFetchHooks) ([]byte, error) {
		data, _, fErr := m.fetchHLSBytesWithRetry(ctx, job.opts, targetURI, br, maxBytes, job.trackLabel, hooks)
		if fErr == nil {
			return data, nil
		}
		if !isHLSRefreshableHTTP(fErr) || job.refreshPlaylist == nil {
			return nil, fErr
		}
		wantSeq := playlist.Segments[segIdx].Seq
		refreshed, rErr := job.refreshPlaylist()
		if rErr != nil {
			if errors.Is(rErr, errHLSRefreshExhausted) {
				return nil, fErr
			}
			return nil, rErr
		}
		if len(refreshed.Segments) == 0 {
			return nil, fErr
		}
		// Match remaining segment by media sequence, falling back to same relative index.
		matchedIdx := -1
		for i, s := range refreshed.Segments {
			if s.Seq == wantSeq {
				matchedIdx = i
				break
			}
		}
		if matchedIdx < 0 && segIdx < len(refreshed.Segments) {
			matchedIdx = segIdx
		}
		if matchedIdx < 0 || matchedIdx >= len(refreshed.Segments) {
			return nil, &site.Error{
				Site:    job.opts.Transport.Site,
				Kind:    site.ErrKindSchemaChanged,
				Message: "刷新后的 HLS 播放列表无法匹配当前分片序号",
			}
		}
		// Replace remaining playlist segments cleanly from matchedIdx onward.
		if matchedIdx == segIdx {
			playlist = refreshed
			totalSegs = len(playlist.Segments)
		} else {
			merged := make([]hlsremux.Segment, 0, segIdx+len(refreshed.Segments)-matchedIdx)
			merged = append(merged, playlist.Segments[:segIdx]...)
			merged = append(merged, refreshed.Segments[matchedIdx:]...)
			playlist.Segments = merged
			totalSegs = len(playlist.Segments)
		}
		nextTarget := playlist.Segments[segIdx].URI
		nextBR := playlist.Segments[segIdx].ByteRange
		if isInit {
			nextTarget = playlist.Segments[segIdx].MapURI
			nextBR = playlist.Segments[segIdx].MapByteRange
		}
		data, _, fErr = m.fetchHLSBytesWithRetry(ctx, job.opts, nextTarget, nextBR, maxBytes, job.trackLabel, hooks)
		return data, fErr
	}

	var fetchedDurSec float64
	for i := 0; i < startIdx && i < len(playlist.Segments); i++ {
		if playlist.Segments[i].Duration > 0 {
			fetchedDurSec += playlist.Segments[i].Duration
		}
	}
	if canResume && startIdx > 0 && job.opts.Task != nil {
		estStream := estimateHLSTotalBytesWithFallback(totalFetched, totalFetched, fetchedDurSec, playlistDur, startIdx, totalSegs, job.variantBandwidth, 0)
		m.publishHLSTaskProgress(
			job.opts.Task, job.opts.Role, job.relFinal, "downloading",
			job.baseFetched+totalFetched, job.baseFetched+estStream, 0,
			formatHLSSegmentPhase(job.hasSeparateAudio, job.audioOnly, startIdx, totalSegs), true,
		)
	}

	lastProgressAt := time.Now()
	var windowBytes int64
	var lastSpeedBps int64
	lastDiskCheckSeg := -1

	for segIdx := startIdx; segIdx < len(playlist.Segments); segIdx++ {
		if err := ctx.Err(); err != nil {
			return hlsStreamResult{}, err
		}
		// Periodic disk headroom check every 16 segments.
		if lastDiskCheckSeg < 0 || segIdx-lastDiskCheckSeg >= 16 {
			if err := checkHLSDiskFloor(job.opts, filepath.Dir(job.partPath), defaultHLSVODMinFreeBytes); err != nil {
				return hlsStreamResult{}, err
			}
			lastDiskCheckSeg = segIdx
		}

		seg := playlist.Segments[segIdx]

		// Handle #EXT-X-MAP for fMP4 playlists.
		if mode == "fmp4" && seg.MapURI != "" && fmp4MapKey(seg.MapURI, seg.MapByteRange) != fmp4CurrentMap {
			initRaw, err := fetchWithRefresh(segIdx, seg.MapURI, seg.MapByteRange, defaultHLSVODMaxInitBytes, true, hlsFetchHooks{})
			if err != nil {
				return hlsStreamResult{}, err
			}
			seg = playlist.Segments[segIdx]
			parsedInit, err := hlsremux.ValidateFMP4Init(initRaw, job.audioOnly)
			if err != nil {
				return hlsStreamResult{}, mapHLSRemuxError(job.opts.Transport.Site, err)
			}
			if !fmp4InitWritten {
				n, wErr := partFile.Write(initRaw)
				if wErr != nil {
					return hlsStreamResult{}, wErr
				}
				committedBytes += int64(n)
				fmp4InitInfo = parsedInit
				fmp4InitWritten = true
			} else if parsedInit.Fingerprint != fmp4InitInfo.Fingerprint {
				return hlsStreamResult{}, mapHLSRemuxError(job.opts.Transport.Site, &hlsremux.UnsupportedError{
					Media:  job.trackLabel,
					Reason: "HLS fMP4 分段中途变更初始化头，暂不支持合并",
				})
			}
			fmp4CurrentMap = fmp4MapKey(seg.MapURI, seg.MapByteRange)
		}

		var inFlightBytes int64
		var segContentLen int64
		segHooks := hlsFetchHooks{
			onAttemptReset: func() {
				if inFlightBytes > 0 {
					windowBytes -= inFlightBytes
					if windowBytes < 0 {
						windowBytes = 0
					}
				}
				inFlightBytes = 0
				segContentLen = 0
			},
			onChunk: func(delta int64, contentLen int64) {
				if delta <= 0 {
					return
				}
				inFlightBytes += delta
				windowBytes += delta
				if contentLen > 0 {
					segContentLen = contentLen
				}
				if job.opts.Task == nil {
					return
				}
				now := time.Now()
				elapsed := now.Sub(lastProgressAt)
				if elapsed < job.opts.ProgressInterval {
					return
				}
				speedBps := lastSpeedBps
				if elapsed > 0 && windowBytes > 0 {
					speedBps = int64(float64(windowBytes) / elapsed.Seconds())
					lastSpeedBps = speedBps
				}
				curFetched := totalFetched + inFlightBytes
				estStream := estimateHLSTotalBytesWithFallback(
					totalFetched, curFetched, fetchedDurSec, playlistDur, segIdx, totalSegs, job.variantBandwidth, segContentLen,
				)
				m.publishHLSTaskProgress(
					job.opts.Task, job.opts.Role, job.relFinal, "downloading",
					job.baseFetched+curFetched, job.baseFetched+estStream, speedBps,
					formatHLSSegmentPhase(job.hasSeparateAudio, job.audioOnly, segIdx, totalSegs), true,
				)
				lastProgressAt = time.Now()
				windowBytes = 0
			},
		}

		segBytes, err := fetchWithRefresh(segIdx, seg.URI, seg.ByteRange, job.opts.MaxSegmentBytes, false, segHooks)
		if err != nil {
			return hlsStreamResult{}, err
		}
		seg = playlist.Segments[segIdx]
		if err := ctx.Err(); err != nil {
			return hlsStreamResult{}, err
		}

		if mode == "ts" {
			if err := tsRemuxer.FeedSegment(ctx, segBytes, seg.Discontinuity); err != nil {
				return hlsStreamResult{}, mapHLSRemuxError(job.opts.Transport.Site, err)
			}
			committedBytes = tsRemuxer.State().FMP4.WrittenBytes
		} else {
			if !fmp4InitWritten {
				return hlsStreamResult{}, &site.Error{
					Site:    job.opts.Transport.Site,
					Kind:    site.ErrKindSchemaChanged,
					Message: "HLS fMP4 分片缺少初始化分片",
				}
			}
			normBytes, nextTimeline, err := hlsremux.ValidateAndNormalizeFMP4Segment(
				segBytes, fmp4InitInfo, seg.Discontinuity, fmp4Timeline, nil,
			)
			if err != nil {
				return hlsStreamResult{}, mapHLSRemuxError(job.opts.Transport.Site, err)
			}
			n, wErr := partFile.Write(normBytes)
			if wErr != nil {
				return hlsStreamResult{}, wErr
			}
			committedBytes += int64(n)
			fmp4Timeline = nextTimeline
		}

		totalFetched += int64(len(segBytes))
		if seg.Duration > 0 {
			fetchedDurSec += seg.Duration
		}
		committedCount := segIdx + 1
		snap := buildCheckpoint(committedCount, seg.Seq)
		pendingCP = &snap

		nowCP := time.Now()
		if segIdx == startIdx ||
			committedCount == totalSegs ||
			committedCount-lastCheckpointedSeg >= defaultHLSVODCheckpointMaxSegs ||
			nowCP.Sub(lastCheckpointAt) >= defaultHLSVODCheckpointInterval {
			if err := writeCheckpoint(snap); err != nil {
				return hlsStreamResult{}, err
			}
		}

		if job.opts.Task != nil {
			now := time.Now()
			elapsed := now.Sub(lastProgressAt)
			if elapsed >= job.opts.ProgressInterval || segIdx == startIdx || committedCount == totalSegs {
				speedBps := lastSpeedBps
				if elapsed > 0 && windowBytes > 0 {
					speedBps = int64(float64(windowBytes) / elapsed.Seconds())
					lastSpeedBps = speedBps
				}
				estStream := estimateHLSTotalBytesWithFallback(
					totalFetched, totalFetched, fetchedDurSec, playlistDur, committedCount, totalSegs, job.variantBandwidth, 0,
				)
				m.publishHLSTaskProgress(
					job.opts.Task, job.opts.Role, job.relFinal, "downloading",
					job.baseFetched+totalFetched, job.baseFetched+estStream, speedBps,
					formatHLSSegmentPhase(job.hasSeparateAudio, job.audioOnly, committedCount, totalSegs), true,
				)
				if windowBytes > 0 || elapsed >= job.opts.ProgressInterval {
					lastProgressAt = time.Now()
					windowBytes = 0
				}
			}
		}
	}

	if mode == "ts" && tsRemuxer != nil {
		if err := tsRemuxer.Finish(); err != nil {
			return hlsStreamResult{}, mapHLSRemuxError(job.opts.Transport.Site, err)
		}
		committedBytes = tsRemuxer.State().FMP4.WrittenBytes
	}
	if err := partFile.Sync(); err != nil {
		return hlsStreamResult{}, err
	}
	if totalSegs > 0 && committedBytes > 0 && (lastCheckpointedSeg < totalSegs || lastCheckpointedBytes != committedBytes) {
		finalSnap := buildCheckpoint(totalSegs, playlist.Segments[totalSegs-1].Seq)
		if err := writeCheckpoint(finalSnap); err != nil {
			return hlsStreamResult{}, err
		}
	}
	if err := closePart(); err != nil {
		return hlsStreamResult{}, err
	}
	return hlsStreamResult{
		totalFetched: totalFetched,
		committed:    committedBytes,
	}, nil
}

func estimateHLSTotalBytesWithFallback(
	committedBytes, curFetchedBytes int64,
	fetchedDur, totalDur float64,
	doneSegs, totalSegs int,
	variantBandwidthBps, segContentLen int64,
) int64 {
	if doneSegs >= totalSegs && totalSegs > 0 {
		return curFetchedBytes
	}
	var est int64
	if doneSegs > 0 && committedBytes > 0 {
		est = estimateHLSTotalBytes(committedBytes, fetchedDur, totalDur, doneSegs, totalSegs)
	} else {
		if variantBandwidthBps > 0 && totalDur > 0 {
			est = int64(float64(variantBandwidthBps) / 8.0 * totalDur)
		} else if segContentLen > 0 && totalSegs > 0 {
			est = segContentLen * int64(totalSegs)
		}
	}
	if est < curFetchedBytes {
		est = curFetchedBytes
	}
	return est
}

func estimateHLSTotalBytes(fetchedBytes int64, fetchedDur, totalDur float64, doneSegs, totalSegs int) int64 {
	if fetchedBytes <= 0 {
		return 0
	}
	if doneSegs >= totalSegs {
		return fetchedBytes
	}
	var est int64
	if fetchedDur > 0 && totalDur > fetchedDur {
		est = int64(float64(fetchedBytes) * (totalDur / fetchedDur))
	} else if doneSegs > 0 && totalSegs > doneSegs {
		est = fetchedBytes * int64(totalSegs) / int64(doneSegs)
	}
	if est < fetchedBytes {
		est = fetchedBytes
	}
	return est
}

func loadHLSCheckpoint(statePath, partPath, wantMode string, wantSegments int, wantDurSec float64) (hlsVODCheckpoint, bool) {
	raw, err := os.ReadFile(statePath)
	if err != nil {
		return hlsVODCheckpoint{}, false
	}
	var cp hlsVODCheckpoint
	if err := json.Unmarshal(raw, &cp); err != nil {
		return hlsVODCheckpoint{}, false
	}
	if cp.Version != hlsVODCheckpointVersion || cp.Mode != wantMode {
		return hlsVODCheckpoint{}, false
	}
	if cp.CompletedSegments <= 0 || cp.CompletedSegments > wantSegments || cp.TotalSegments != wantSegments {
		return hlsVODCheckpoint{}, false
	}
	if cp.CommittedBytes <= 8 {
		return hlsVODCheckpoint{}, false
	}
	if wantDurSec > 0 && cp.PlaylistDurSec > 0 && math.Abs(cp.PlaylistDurSec-wantDurSec) > 2.0 {
		return hlsVODCheckpoint{}, false
	}
	info, err := os.Stat(partPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() < cp.CommittedBytes {
		return hlsVODCheckpoint{}, false
	}
	f, err := os.Open(partPath)
	if err != nil {
		return hlsVODCheckpoint{}, false
	}
	var hdr [8]byte
	_, rErr := io.ReadFull(f, hdr[:])
	_ = f.Close()
	if rErr != nil || !bytes.Equal(hdr[4:8], []byte("ftyp")) {
		return hlsVODCheckpoint{}, false
	}
	return cp, true
}

func cloneTrackEndMap(in map[uint32]uint64) map[uint32]uint64 {
	out := make(map[uint32]uint64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneTrackOffsetMap(in map[uint32]int64) map[uint32]int64 {
	out := make(map[uint32]int64, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func fmp4MapKey(uri string, br *hlsremux.ByteRange) string {
	if br == nil {
		return uri
	}
	return fmt.Sprintf("%s#%d@%d", uri, br.Length, br.Offset)
}

func mapHLSRemuxError(siteID site.ID, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return err
	}
	var encErr *hlsremux.EncryptedError
	if errors.As(err, &encErr) {
		return &EncryptedMediaError{
			BoxType: encErr.BoxType,
			Reason:  encErr.Reason,
		}
	}
	var unsupErr *hlsremux.UnsupportedError
	if errors.As(err, &unsupErr) {
		return &site.Error{
			Site:        siteID,
			Kind:        site.ErrKindBlocked,
			Unsupported: true,
			Message:     unsupErr.Error(),
		}
	}
	var fmtErr *hlsremux.FormatError
	if errors.As(err, &fmtErr) {
		return &site.Error{
			Site:    siteID,
			Kind:    site.ErrKindSchemaChanged,
			Message: fmtErr.Reason,
			Err:     fmtErr.Err,
		}
	}
	if errors.Is(err, hlsremux.ErrNoMediaSamples) {
		return &site.Error{
			Site:    siteID,
			Kind:    site.ErrKindSchemaChanged,
			Message: "HLS 分段流未产生可解码的媒体样本",
		}
	}
	return &MP4ValidationError{Reason: "HLS 媒体封装失败", Err: err}
}

func (m *Manager) fetchHLSBytesWithRetry(
	ctx context.Context,
	opts HLSVODOptions,
	rawURL string,
	br *hlsremux.ByteRange,
	maxBytes int64,
	label string,
	hooks hlsFetchHooks,
) ([]byte, string, error) {
	if err := opts.Transport.ValidateURL(rawURL); err != nil {
		return nil, rawURL, err
	}
	httpClient := m.transportHTTPClient(opts.Transport)
	relFile := hlsTaskRelPath(opts.Task, opts.FinalPath)

	reqTimeout := opts.SegmentTimeout
	if label == "playlist" && (reqTimeout <= 0 || reqTimeout > defaultHLSVODPlaylistTimeout) {
		reqTimeout = defaultHLSVODPlaylistTimeout
	}

	var lastErr error
	for attempt := 1; attempt <= defaultHLSVODSegmentAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, rawURL, err
		}
		if hooks.onAttemptReset != nil {
			hooks.onAttemptReset()
		}
		data, finalURL, retryable, statusCode, err := m.fetchHLSBytesOnce(ctx, httpClient, opts.Transport, rawURL, br, maxBytes, opts.ReadIdleTimeout, reqTimeout, hooks)
		if err == nil {
			m.noteHealthyMediaHost(opts.Transport.Site, rawURL)
			return data, finalURL, nil
		}
		lastErr = err

		finalHost := ""
		if u, pErr := url.Parse(finalURL); pErr == nil {
			finalHost = strings.ToLower(strings.TrimSpace(u.Hostname()))
		}
		errKind := classifyDownloadError(err)
		if opts.Task != nil {
			m.recordAttemptHost(opts.Task, relFile, int64(attempt), rawURL, finalHost, attempt, errKind, statusCode)
		}
		m.logDownloadAttemptFailure(opts.Transport.Site, opts.Task, relFile, 0, rawURL, finalHost, attempt, errKind, statusCode, err)

		if site.IsKind(err, site.ErrKindBlocked) {
			m.noteFailedMediaHost(opts.Transport.Site, rawURL, mediaHostRedirectBlockedTTL)
		}
		if !retryable || attempt == defaultHLSVODSegmentAttempts {
			if retryable {
				m.noteFailedMediaHost(opts.Transport.Site, rawURL, mediaHostTransportFailedTTL)
				return nil, finalURL, &networkPauseError{
					message: fmt.Sprintf("HLS %s 下载重试失败，已暂停等待网络恢复", label),
					err:     err,
				}
			}
			return nil, finalURL, err
		}
		if sleepErr := m.sleepHLSBackoff(ctx, attempt); sleepErr != nil {
			return nil, finalURL, sleepErr
		}
	}
	return nil, rawURL, lastErr
}

func (m *Manager) sleepHLSBackoff(ctx context.Context, attempt int) error {
	scale := m.backoffScale
	if scale <= 0 {
		scale = time.Second
	}
	delay := scale * time.Duration(1<<uint(min(attempt-1, 3)))
	if delay > 8*time.Second {
		delay = 8 * time.Second
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (m *Manager) fetchHLSBytesOnce(
	ctx context.Context,
	httpClient *http.Client,
	transport site.MediaTransportSpec,
	rawURL string,
	br *hlsremux.ByteRange,
	maxBytes int64,
	readIdleTimeout time.Duration,
	reqTimeout time.Duration,
	hooks hlsFetchHooks,
) (data []byte, finalURL string, retryable bool, statusCode int, err error) {
	reqCtx := ctx
	var cancelReq context.CancelFunc
	if reqTimeout > 0 {
		reqCtx, cancelReq = context.WithTimeout(ctx, reqTimeout)
		defer cancelReq()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, rawURL, false, 0, &site.Error{
			Site:    transport.Site,
			Kind:    site.ErrKindBadRequest,
			Message: "创建 HLS 请求失败",
			Err:     site.UnwrapURLError(err),
		}
	}
	transport.ApplyHeaders(req)
	if br != nil && br.Length > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", br.Offset, br.Offset+br.Length-1))
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, rawURL, false, 0, ctx.Err()
		}
		var se *site.Error
		if errors.As(err, &se) {
			return nil, rawURL, false, se.HTTPStatus, se
		}
		if reqCtx.Err() != nil {
			return nil, rawURL, true, 0, &site.Error{
				Site:    transport.Site,
				Kind:    site.ErrKindNetwork,
				Message: "请求 HLS 媒体节点超时",
				Err:     reqCtx.Err(),
			}
		}
		return nil, rawURL, true, 0, &site.Error{
			Site:    transport.Site,
			Kind:    site.ErrKindNetwork,
			Message: "请求 HLS 媒体节点失败",
			Err:     site.UnwrapURLError(err),
		}
	}
	defer resp.Body.Close()

	finalURL = rawURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	statusCode = resp.StatusCode

	switch statusCode {
	case http.StatusOK, http.StatusPartialContent:
	case http.StatusPreconditionFailed:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, finalURL, false, statusCode, &site.Error{
			Site:       transport.Site,
			Kind:       site.ErrKindRiskControl,
			HTTPStatus: statusCode,
			Message:    "HLS 请求触发风控，已暂停",
		}
	case http.StatusTooManyRequests:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, finalURL, false, statusCode, &site.Error{
			Site:       transport.Site,
			Kind:       site.ErrKindRateLimited,
			HTTPStatus: statusCode,
			Message:    "HLS 请求触发限流，已暂停",
		}
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusGone:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, finalURL, false, statusCode, &hlsRefreshableHTTPError{
			site:   transport.Site,
			status: statusCode,
		}
	case http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, finalURL, false, statusCode, &site.Error{
			Site:       transport.Site,
			Kind:       site.ErrKindUnavailable,
			HTTPStatus: statusCode,
			Message:    "HLS 媒体分片不存在 (HTTP 404)",
		}
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		isRetryable := statusCode >= 500 || statusCode == http.StatusRequestTimeout
		return nil, finalURL, isRetryable, statusCode, &site.Error{
			Site:       transport.Site,
			Kind:       site.ErrKindNetwork,
			HTTPStatus: statusCode,
			Message:    fmt.Sprintf("HLS 媒体请求失败 (HTTP %d)", statusCode),
		}
	}

	readLimit := maxBytes
	if br != nil && statusCode == http.StatusOK && br.EndExclusive() > readLimit {
		// Server ignored Range on a byte-range segment; enforce cap safely.
		if br.EndExclusive() <= maxBytes*2 {
			readLimit = br.EndExclusive()
		}
	}

	if readIdleTimeout <= 0 {
		readIdleTimeout = defaultHLSVODReadIdleTimeout
	}
	idleReader := site.WrapIdleReadCloser(resp.Body, readIdleTimeout, func() error {
		return &site.Error{
			Site:    transport.Site,
			Kind:    site.ErrKindNetwork,
			Message: "HLS 媒体读取空闲超时",
		}
	})
	defer idleReader.Close()

	var body []byte
	if resp.ContentLength > 0 && resp.ContentLength <= readLimit {
		prealloc := resp.ContentLength
		if prealloc > 4<<20 {
			prealloc = 4 << 20
		}
		body = make([]byte, 0, prealloc)
	}
	var scratch [32 << 10]byte
	for {
		n, rErr := idleReader.Read(scratch[:])
		if n > 0 {
			if int64(len(body))+int64(n) > readLimit {
				return nil, finalURL, false, statusCode, &site.Error{
					Site:    transport.Site,
					Kind:    site.ErrKindSchemaChanged,
					Message: "HLS 媒体响应超过大小上限",
				}
			}
			body = append(body, scratch[:n]...)
			if hooks.onChunk != nil {
				hooks.onChunk(int64(n), resp.ContentLength)
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			if ctx.Err() != nil {
				return nil, finalURL, false, statusCode, ctx.Err()
			}
			if reqCtx.Err() != nil {
				return nil, finalURL, true, statusCode, &site.Error{
					Site:    transport.Site,
					Kind:    site.ErrKindNetwork,
					Message: "HLS 媒体分片下载超时",
					Err:     reqCtx.Err(),
				}
			}
			return nil, finalURL, true, statusCode, &site.Error{
				Site:    transport.Site,
				Kind:    site.ErrKindNetwork,
				Message: "读取 HLS 媒体数据失败",
				Err:     site.UnwrapURLError(rErr),
			}
		}
	}
	if resp.ContentLength > 0 && int64(len(body)) != resp.ContentLength {
		return nil, finalURL, true, statusCode, &site.Error{
			Site:    transport.Site,
			Kind:    site.ErrKindNetwork,
			Message: fmt.Sprintf("HLS 媒体分片长度不完整（期望 %d，实收 %d）", resp.ContentLength, len(body)),
		}
	}

	if br != nil && br.Length > 0 {
		if statusCode == http.StatusPartialContent {
			if int64(len(body)) != br.Length {
				return nil, finalURL, true, statusCode, &site.Error{
					Site:    transport.Site,
					Kind:    site.ErrKindNetwork,
					Message: fmt.Sprintf("HLS 分片 Range 长度不匹配（期望 %d，实收 %d）", br.Length, len(body)),
				}
			}
		} else if statusCode == http.StatusOK {
			if br.Offset < 0 || br.EndExclusive() > int64(len(body)) {
				return nil, finalURL, false, statusCode, &site.Error{
					Site:    transport.Site,
					Kind:    site.ErrKindSchemaChanged,
					Message: "HLS 分片字节范围越界",
				}
			}
			body = body[br.Offset:br.EndExclusive()]
		}
	}

	return body, finalURL, false, statusCode, nil
}
