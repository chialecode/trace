package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

// videoVia records why a new video item sits under another creator's folder:
// bilibili/<mid>/forwards/<bvid> is a forwarder's, bilibili/<mid>/videos/<bvid>
// with mid a collaboration member is that member's (DEC-056). Anything else,
// including the uploader's own folder, has none.
func videoVia(root, itemDir string, detail site.VideoDetail, t *Task) *library.ItemVia {
	rel, err := filepath.Rel(root, itemDir)
	if err != nil {
		return nil
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 4 || parts[0] != "bilibili" {
		return nil
	}
	mid, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || mid <= 0 || mid == detail.Author.Mid {
		return nil
	}
	switch parts[2] {
	case "forwards":
		return &library.ItemVia{Reason: library.ViaForward, Site: "bilibili", UID: parts[1], Name: t.ViaName, DynamicID: t.ViaDynamicID}
	case "videos":
		if member, ok := detail.StaffMember(mid); ok {
			return &library.ItemVia{Reason: library.ViaCollab, Site: "bilibili", UID: parts[1], Name: member.Name}
		}
	}
	return nil
}

type partCacheOutcome struct {
	upgraded            bool
	partDegraded        bool
	degradedReason      *qualityDowngradeReason
	availableDowngraded bool
}

func (m *Manager) executeVideoTask(ctx context.Context, task *Task) error {
	return m.cacheVideoPartWithDetail(ctx, task, false, true, nil, nil)
}

func (m *Manager) executeVideoTaskWithDetail(ctx context.Context, task *Task, prefetched *site.VideoDetail) error {
	return m.cacheVideoPartWithDetail(ctx, task, false, true, nil, prefetched)
}

func (m *Manager) cacheVideoPart(ctx context.Context, t *Task, upgrade, allowStandardStamp bool, outcome *partCacheOutcome) (result error) {
	return m.cacheVideoPartWithDetail(ctx, t, upgrade, allowStandardStamp, outcome, nil)
}

func (m *Manager) cacheVideoPartWithDetail(ctx context.Context, t *Task, upgrade, allowStandardStamp bool, outcome *partCacheOutcome, prefetched *site.VideoDetail) (result error) {
	unlock, err := m.lockItem(ctx, t.TargetID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	cfg := m.dlSettings
	m.mu.Unlock()

	storedMode, selectedPages := m.taskResolutionAndPages(t.TaskID)
	mode := effectiveConflictResolution(ctx, t.ConflictResolution, storedMode)
	forceOverwrite := effectiveForceOverwrite(ctx, t.Source, t.ForceOverwrite, m.taskForceOverwrite(t.TaskID))

	preMeta, preExists, _ := m.lib.GetItem(t.TargetID)
	if preExists && preMeta.ItemDir != "" {
		_, _ = m.recoverItemSwapLocked(preMeta.ItemDir, preMeta)
		preMeta, preExists, _ = m.lib.GetItem(t.TargetID)
	}

	var detail site.VideoDetail
	switch {
	case prefetched != nil:
		detail = *prefetched
	default:
		if cached, ok := m.takeTaskVideoDetail(t.TaskID); ok {
			detail = cached
		} else {
			if m.client == nil {
				return m.requireBiliAuth("download:video")
			}
			detail, err = m.client.VideoDetail(ctx, t.TargetID)
			if err != nil {
				if preExists && localHasProtectedContent(preMeta) && isDegradedSiteError(err) {
					return wrapRemoteDegraded(err)
				}
				return err
			}
		}
	}

	meta, exists, err := m.lib.GetItem(detail.BVID)
	if err != nil {
		return err
	}
	if exists && meta.ItemDir != "" {
		_, _ = m.recoverItemSwapLocked(meta.ItemDir, meta)
		meta, exists, err = m.lib.GetItem(detail.BVID)
		if err != nil {
			return err
		}
	}
	hasProtectedLocal := exists && localHasProtectedContent(meta)

	if detail.IsUpowerLocked() {
		upowerErr := site.NewUpowerLockedError("/x/web-interface/wbi/view")
		if hasProtectedLocal {
			return wrapRemoteDegraded(upowerErr)
		}
		return upowerErr
	}

	if hasProtectedLocal {
		if mode == ConflictResolveKeepBoth || mode == ConflictResolveUseRemote || forceOverwrite {
			effectiveMode := mode
			if effectiveMode == "" {
				effectiveMode = ConflictResolveUseRemote
			}
			return m.executeBilibiliVideoConflictReplace(ctx, t, detail, meta, effectiveMode, selectedPages)
		}
		notice, isConflict, degErr := classifyBilibiliVideoVsLocal(meta, detail, t)
		if degErr != nil {
			return degErr
		}
		if isConflict {
			detailCopy := detail
			notice.PrefetchedVideo = &detailCopy
			m.emitConflict(notice)
			return ErrConflictDetected
		}
	}

	remoteCIDs := make(map[int64]bool, len(detail.Pages))
	for _, rp := range detail.Pages {
		if rp.CID > 0 {
			remoteCIDs[rp.CID] = true
		}
	}

	var page site.VideoPage
	for _, candidate := range detail.Pages {
		if t.CID > 0 && candidate.CID == t.CID || t.CID == 0 && candidate.Page == max(1, t.Page) {
			page = candidate
			break
		}
	}
	if page.CID <= 0 {
		unavailErr := &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "请求的分 P 已不可用"}
		if hasProtectedLocal {
			return wrapRemoteDegraded(unavailErr)
		}
		return unavailErr
	}
	if t.LinkedVideo {
		if sib, ok, sErr := m.findSiblingNonTerminalVideoTask(taskOwnerID(t), detail.BVID, page.CID); sErr != nil {
			return sErr
		} else if ok {
			return &siblingTaskFileOwnedError{
				TaskID: sib.TaskID,
				Status: sib.Status,
				Path:   fmt.Sprintf("P%02d", page.Page),
			}
		}
	}
	t.CID, t.Page, t.Title, t.PartTitle = page.CID, page.Page, detail.Title, page.Title
	t.Mid, t.AuthorName, t.AuthorFace, t.CoverURL = detail.Author.Mid, detail.Author.Name, detail.Author.Face, detail.Cover
	if !exists {
		meta = library.ItemMetadata{Version: 1, Site: "bilibili", Kind: "video", ID: "video:" + detail.BVID, Status: "partial"}
		root := m.lib.CacheDir()
		dir := filepath.Join(root, "bilibili", strconv.FormatInt(detail.Author.Mid, 10), "videos", detail.BVID)
		if t.ItemDir != "" {
			dir = t.ItemDir
		}
		meta.ItemDir, err = library.EnsureWithinRoot(root, dir)
		if err != nil {
			return err
		}
		meta.Via = videoVia(root, meta.ItemDir, detail, t)
	}
	if err := os.MkdirAll(meta.ItemDir, 0700); err != nil {
		return err
	}
	t.ItemDir, t.ItemKey = meta.ItemDir, library.CanonicalItemKey("bilibili", "video", detail.BVID)

	var old library.VideoPartRecord
	if page.CID > 0 {
		for _, part := range meta.Parts {
			if part.CID == page.CID {
				old = part
				break
			}
		}
	}
	if old.File == "" && old.CID == 0 {
		for _, part := range meta.Parts {
			if part.Page == page.Page && (part.CID == 0 || page.CID == 0 || part.CID == page.CID) {
				old = part
				break
			}
		}
	}
	// DEC-102: Preserve existing local page slot for a CID whose remote page number
	// shifted after author removed an earlier part, and avoid colliding with a
	// retained author-removed local part when saving a newly added CID.
	localPage := page.Page
	if old.Page > 0 {
		localPage = old.Page
	} else if page.CID > 0 {
		occupiedByOtherCID := false
		maxExistingPage := 0
		for _, part := range meta.Parts {
			if part.Page > maxExistingPage {
				maxExistingPage = part.Page
			}
			if part.Page == localPage && part.CID > 0 && part.CID != page.CID {
				occupiedByOtherCID = true
			}
		}
		if occupiedByOtherCID {
			localPage = maxExistingPage + 1
		}
	}

	// Pre-download overwrite guard (Invariant #5): NEVER mutate or save item.json
	// before media is verified when local item already has valid cached media!
	if !hasProtectedLocal {
		if exists {
			library.RecordTextHistoryOnUpdate(&meta, detail.Title, detail.Desc, "video_cache", time.Now().UTC())
		} else {
			meta.Title, meta.Desc = detail.Title, detail.Desc
		}
		meta.URL, meta.PubTs, meta.Duration = detail.CanonicalURL, detail.PubTs, detail.Duration
		meta.Links = buildSiteItemLinks(detail.Links, meta.Links)
		meta.RemotePartCount = len(detail.Pages)
		meta.Author = library.ItemAuthor{Mid: detail.Author.Mid, Name: detail.Author.Name, Face: detail.Author.Face}
		meta.DirectCached = meta.DirectCached || !t.LinkedVideo
		for _, candidate := range detail.Pages {
			if !containsPage(meta.ExpectedPages, candidate.Page) {
				meta.ExpectedPages = append(meta.ExpectedPages, candidate.Page)
			}
		}
		// Persist the expected pages before media requests on fresh caches, so a
		// paused first page never leaves a green item claiming to contain the whole video.
		if err := m.saveVideoManifest(t, &meta, false); err != nil {
			return err
		}
	}
	defer func() {
		if result != nil && !hasProtectedLocal {
			if isSiblingTaskFileOwnedError(result) {
				// Another non-terminal task already owns this video's checkpoint file;
				// preserve the existing manifest and its missing reason untouched.
				return
			}
			if !isStopError(result) && !mediaIsValid(meta, fmt.Sprintf("P%02d.mp4", localPage)) && !mediaIsValid(meta, old.File) {
				addMissing(&meta, fmt.Sprintf("P%02d.media", localPage), "分 P 尚未完成 ("+classifyDownloadError(result)+")")
			}
			if saveErr := m.saveVideoManifest(t, &meta, false); saveErr != nil {
				result = saveErr
			}
		}
		if result == nil && len(meta.Missing) > 0 {
			t.Status = "partial"
		}
	}()

	applyVerifiedHeaderUpdates := func() {
		library.RecordTextHistoryOnUpdate(&meta, detail.Title, detail.Desc, "video_cache", time.Now().UTC())
		meta.Links = buildSiteItemLinks(detail.Links, meta.Links)
		meta.URL, meta.PubTs, meta.Duration = detail.CanonicalURL, detail.PubTs, detail.Duration
		meta.RemotePartCount = len(detail.Pages)
		meta.Author = library.ItemAuthor{Mid: detail.Author.Mid, Name: detail.Author.Name, Face: detail.Author.Face}
		meta.DirectCached = meta.DirectCached || !t.LinkedVideo
		localPageByCID := make(map[int64]int, len(meta.Parts))
		for _, p := range meta.Parts {
			if p.CID > 0 && p.Page > 0 {
				localPageByCID[p.CID] = p.Page
			}
		}
		for _, candidate := range detail.Pages {
			candPage := candidate.Page
			if lp, ok := localPageByCID[candidate.CID]; ok {
				candPage = lp
			} else if candidate.CID == page.CID {
				candPage = localPage
			}
			if !containsPage(meta.ExpectedPages, candPage) {
				meta.ExpectedPages = append(meta.ExpectedPages, candPage)
			}
		}
	}

	if !hasProtectedLocal {
		if err := m.saveVideoCover(ctx, t, &meta, detail.Cover, cfg); err != nil {
			return err
		}
	}
	if !upgrade && old.File != "" && mediaIsValid(meta, old.File) {
		applyVerifiedHeaderUpdates()
		if err := m.saveVideoCover(ctx, t, &meta, detail.Cover, cfg); err != nil {
			return err
		}
		if _, dErr := m.defragmentLocalVideoSidecars(ctx, &meta); dErr != nil {
			if isStorageError(dErr) || ctx.Err() != nil {
				return dErr
			}
		}
		for _, media := range meta.Media {
			if media.Path == old.File || strings.HasPrefix(media.Path, fmt.Sprintf("P%02d.", localPage)) {
				m.setFileProgress(t, media.Role, media.Path, "completed", media.Bytes, media.Bytes, 0)
			}
		}
		chaptersOK, extraErr := m.saveVideoExtras(ctx, t, &meta, &old, cfg, detail.AID)
		meta.Parts = mergePartRecords(meta.Parts, old)
		if extraErr != nil {
			return extraErr
		}
		return m.saveVideoManifest(t, &meta, allowStandardStamp && chaptersOK && allRemotePartsExtrasReady(meta, cfg, remoteCIDs))
	}
	opts := site.PlaySelectionOptions{
		PreferredCodec:      cfg.PreferredVideoCodec,
		CodecOrder:          cfg.CodecOrder,
		PreferLosslessAudio: cfg.PreferLosslessAudio,
		PreferDolbyAudio:    cfg.PreferDolbyAudio,
		TargetQn:            targetQuality(cfg.VideoQuality),
		ExpectedDurationSec: page.Duration,
	}
	localExceedsCap := upgrade && old.Video.Quality > 0 && !site.BilibiliVideoAllowedByTargetQn(old.Video.Quality, old.Video.Width, old.Video.Height, opts.TargetQn)
	if localExceedsCap {
		opts.TargetQn = site.BilibiliTargetQnForVideo(old.Video.Quality, old.Video.Width, old.Video.Height)
		opts.PreserveVideoCeiling = &site.VideoQualityCeiling{
			Quality: old.Video.Quality,
			Width:   old.Video.Width,
			Height:  old.Video.Height,
		}
	}
	var plan site.PlayPlan
	if cachedPlan, ok := m.takeCachedBilibiliPlayPlan(detail.BVID, page.CID, opts); ok {
		plan = cachedPlan
		err = nil
	} else {
		if m.client == nil {
			return m.requireBiliAuth("download:video")
		}
		plan, err = m.client.PlayURL(ctx, detail.BVID, page.CID, opts)
	}
	if err != nil {
		if hasProtectedLocal && isDegradedSiteError(err) {
			if outcome != nil {
				outcome.partDegraded = true
			}
			return wrapRemoteDegraded(err)
		}
		return err
	}
	videoUpgraded := false
	if upgrade {
		audioFloor := site.BilibiliEffectiveAudioFloor(old.Audio.Quality, opts, plan.Available)
		audioDowngraded := audioFloor > 0 && (plan.Audio == nil || audioRank(plan.Audio.Quality) < audioRank(audioFloor))
		videoCmp := site.BilibiliCompareVideoQuality(
			plan.Video.Quality, plan.Video.Width, plan.Video.Height,
			old.Video.Quality, old.Video.Width, old.Video.Height,
		)
		if videoCmp < 0 || audioDowngraded {
			if plan.Available.DowngradeHint != "" {
				t.QualityHint = plan.Available.DowngradeHint
			}
			localPartBytes := findBilibiliPartLocalBytes(meta, old)
			reason := bilibiliPartDowngradeReason(
				localPage, old.Video, old.Audio, localPartBytes,
				plan.Mode, plan.Video, audioFloor, plan.Audio,
				videoCmp < 0, audioDowngraded,
			)
			if outcome != nil {
				outcome.partDegraded = true
				cp := reason
				outcome.degradedReason = &cp
			}
			return wrapRemoteDegraded(&site.Error{
				Site:    site.Bilibili,
				Kind:    site.ErrKindUnavailable,
				Message: formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "旧文件已保留"),
			})
		}
		videoUpgraded = !localExceedsCap && videoCmp > 0
		if !videoUpgraded && (plan.Audio == nil || audioRank(plan.Audio.Quality) <= audioRank(old.Audio.Quality)) {
			applyVerifiedHeaderUpdates()
			if err := m.saveVideoCover(ctx, t, &meta, detail.Cover, cfg); err != nil {
				return err
			}
			if _, dErr := m.defragmentLocalVideoSidecars(ctx, &meta); dErr != nil {
				if isStorageError(dErr) || ctx.Err() != nil {
					return dErr
				}
			}
			old.Available = availableRecord(plan)
			chaptersOK, extraErr := m.saveVideoExtras(ctx, t, &meta, &old, cfg, detail.AID)
			meta.Parts = mergePartRecords(meta.Parts, old)
			if extraErr != nil {
				return extraErr
			}
			if outcome != nil {
				outcome.availableDowngraded = plan.Available.Downgraded
			}
			stamp := allowStandardStamp && chaptersOK && allRemotePartsExtrasReady(meta, cfg, remoteCIDs) && !anyPartAvailableDowngraded(meta.Parts) && !HasPendingBilibiliAudioSidecarDefrag(meta)
			return m.saveVideoManifest(t, &meta, stamp)
		}
	}
	t.QualityHint = plan.Available.DowngradeHint
	mp4Rel := fmt.Sprintf("P%02d.mp4", localPage)
	if old.File != "" {
		mp4Rel = old.File
	}
	mp4Path, err := library.ResolveItemPath(meta.ItemDir, mp4Rel)
	if err != nil {
		return err
	}
	if err := m.claimTaskFile(t, meta.ItemDir, mp4Rel, mp4Path); err != nil {
		return err
	}
	m.setFileProgress(t, "video", mp4Rel, "waiting", 0, 0, 0)
	var refreshed *site.PlayPlan
	refresh := func() (site.PlayPlan, error) {
		if refreshed != nil {
			return *refreshed, nil
		}
		if m.client == nil {
			return site.PlayPlan{}, m.requireBiliAuth("download:video")
		}
		fresh, err := m.client.PlayURL(ctx, detail.BVID, page.CID, opts)
		if err == nil {
			refreshed = &fresh
		}
		return fresh, err
	}
	videoURLsFor := func(cand site.SelectedVideoStream) func() ([]string, error) {
		return func() ([]string, error) {
			fresh, err := refresh()
			if err != nil {
				return nil, err
			}
			if fresh.Mode != plan.Mode {
				return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "续传地址的画质或编码发生变化，已保留断点"}
			}
			matched, ok := fresh.VideoStreamMatching(cand.Quality, cand.CodecID, cand.Codecs)
			if !ok {
				return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "续传地址的画质或编码发生变化，已保留断点"}
			}
			return matched.URLs, nil
		}
	}
	audioURLsFor := func(cand site.SelectedAudioStream) func() ([]string, error) {
		return func() ([]string, error) {
			fresh, err := refresh()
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
	var newMedia []library.MediaFile
	var vPath, aPath string
	var intermediate []library.MediaFile
	part := library.VideoPartRecord{
		CID:      page.CID,
		Page:     localPage,
		Title:    page.Title,
		Duration: page.Duration,
		File:     mp4Rel,
		Video: library.PartVideoInfo{
			Quality:     plan.Video.Quality,
			QualityName: plan.Video.QualityName,
			CodecID:     plan.Video.CodecID,
			Codecs:      plan.Video.Codecs,
			Width:       plan.Video.Width,
			Height:      plan.Video.Height,
			FrameRate:   plan.Video.FrameRate,
			Bitrate:     int64(plan.Video.Bandwidth),
		},
		Available: availableRecord(plan),
	}
	// Monotonic supplement protection on same-CID upgrades/completions (Invariant #4):
	// carry forward verified danmaku, subtitle tracks, and Hi-Res/Dolby sidecar audio!
	if old.CID == page.CID {
		if old.Danmaku != "" && mediaIsValid(meta, old.Danmaku) {
			part.Danmaku = old.Danmaku
			part.DanmakuState = "saved"
		}
		if len(old.Subtitles) > 0 || len(old.SubtitleTracks) > 0 {
			for _, subRel := range old.Subtitles {
				if mediaIsValid(meta, subRel) {
					part.Subtitles = append(part.Subtitles, subRel)
				}
			}
			for _, tr := range old.SubtitleTracks {
				if mediaIsValid(meta, tr.VTT) && mediaIsValid(meta, tr.SRT) {
					part.SubtitleTracks = append(part.SubtitleTracks, tr)
				}
			}
			if len(part.Subtitles) > 0 && old.SubtitleState == "saved" {
				part.SubtitleState = "saved"
			}
		}
		if len(old.Chapters) > 0 {
			part.Chapters = append([]library.VideoChapter(nil), old.Chapters...)
		}
		if old.ChaptersChecked || len(old.Chapters) > 0 {
			part.ChaptersChecked = true
		}
		if old.SubtitleIncludesAI {
			part.SubtitleIncludesAI = true
		}
	}

	var summary MuxTrackSummary
	var stagedReadyPath string
	var stageRelToClean string
	var protectedCreatedHigh string
	var protectedMuxStarted bool
	var protectedSwapped bool
	defer func() {
		if result == nil || !hasProtectedLocal || protectedSwapped || isPauseOrStopDownloadError(ctx, result) {
			return
		}
		// Under hasProtectedLocal == true (e.g. kind=upgrade), item.json is never
		// mutated before verified MP4 replacement (Invariant #5). Clean up newly
		// created or previously paused temp staging files owned by this task on
		// terminal failure so untracked .trace-*.m4s/.part files are never left
		// orphaned on disk to trigger ErrKindStorage later.
		for _, media := range intermediate {
			if !isTempStagingPath(media.Path) {
				continue
			}
			m.removeProtectedTempFile(t, meta.ItemDir, media.Path)
		}
		if protectedCreatedHigh != "" {
			m.removeProtectedTempFile(t, meta.ItemDir, protectedCreatedHigh)
		}
		if protectedMuxStarted {
			if full, rErr := library.ResolveItemPath(meta.ItemDir, mp4Rel+storage.TempSuffix); rErr == nil {
				_ = os.Remove(full)
			}
		}
		if stageRelToClean != "" && isTempStagingPath(stageRelToClean) {
			m.removeProtectedTempFile(t, meta.ItemDir, stageRelToClean)
		}
		// Also clean any remaining owned temp staging files for this page carried
		// over from an earlier paused run (e.g. pause after video_stream + partial
		// audio_stream, then resume hits a terminal error on video_stream).
		pageTempPrefix := storage.TempPrefix + fmt.Sprintf("P%02d.", localPage)
		stageID := taskFileIdentity(mp4Rel + stageSuffix)
		matchesPageTemp := func(rel string) bool {
			cleanRel := taskFileIdentity(rel)
			if !isTempStagingPath(cleanRel) {
				return false
			}
			return strings.HasPrefix(cleanRel, pageTempPrefix) || cleanRel == stageID
		}
		var ownedPageTemps []string
		seen := make(map[string]bool)
		collectOwned := func(files []TaskFileProgress, defaultRoot, stripPrefix string) {
			for _, f := range files {
				if !taskFileOwned(f) {
					continue
				}
				fileRoot := defaultRoot
				if f.ItemDir != "" {
					fileRoot = f.ItemDir
				}
				if !sameTaskDir(fileRoot, meta.ItemDir) {
					continue
				}
				rel := filepath.ToSlash(strings.TrimSpace(f.Path))
				if stripPrefix != "" {
					if !strings.HasPrefix(rel, stripPrefix) {
						continue
					}
					rel = strings.TrimPrefix(rel, stripPrefix)
				}
				rel = taskFileIdentity(rel)
				if !matchesPageTemp(rel) || seen[rel] {
					continue
				}
				seen[rel] = true
				ownedPageTemps = append(ownedPageTemps, rel)
			}
		}
		collectOwned(t.Files, t.ItemDir, "")
		if t.ProgressOwner != nil {
			collectOwned(t.ProgressOwner.Files, t.ProgressOwner.ItemDir, t.ProgressPrefix)
		}
		for _, rel := range ownedPageTemps {
			m.removeProtectedTempFile(t, meta.ItemDir, rel)
		}
	}()
	if plan.Mode == "dash" {
		downloadVideo := func() error {
			videoCandidates := make([]site.SelectedVideoStream, 0, 1+len(plan.FallbackVideos))
			videoCandidates = append(videoCandidates, plan.Video)
			videoCandidates = append(videoCandidates, plan.FallbackVideos...)

			var (
				chosenVideo site.SelectedVideoStream
				chosenRel   string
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
				legacyV := fmt.Sprintf("P%02d.video-%d-%d.m4s", localPage, cand.Quality, cand.CodecID)
				vRel := storage.TempPrefix + legacyV
				m.adoptLegacyName(t, meta.ItemDir, legacyV, vRel)
				candPath := filepath.Join(meta.ItemDir, vRel)
				m.setFileProgress(t, "video_stream", vRel, "downloading", 0, 0, 0)
				gotN, gotHash, dErr := m.downloadStreamWithRefresh(ctx, cand.URLs, candPath, t, videoURLsFor(cand))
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
				m.removeTempTaskProgress(t, vRel)
				m.logf("INFO", "download codec fallback: site=bilibili task=%s page=P%02d qn=%d from_codec=%d to_codec=%d",
					taskLogID(t), page.Page, cand.Quality, cand.CodecID, nextCand.CodecID)
			}
			if !downloaded {
				retErr := selectBilibiliVideoFallbackError(firstErr, lastErr)
				if isSiblingTaskFileOwnedError(retErr) {
					m.removeTempTaskProgress(t, lastRel)
				} else if hasProtectedLocal && !isPauseOrStopDownloadError(ctx, retErr) && !isStorageError(retErr) && isTempStagingPath(lastRel) && taskOwnsRel(t, meta.ItemDir, lastRel) {
					m.removeProtectedTempFile(t, meta.ItemDir, lastRel)
				} else {
					m.markVideoDownloadInterrupted(ctx, t, "video_stream", lastRel, retErr)
				}
				return retErr
			}
			part.Video = library.PartVideoInfo{
				Quality:     chosenVideo.Quality,
				QualityName: chosenVideo.QualityName,
				CodecID:     chosenVideo.CodecID,
				Codecs:      chosenVideo.Codecs,
				Width:       chosenVideo.Width,
				Height:      chosenVideo.Height,
				FrameRate:   chosenVideo.FrameRate,
				Bitrate:     int64(chosenVideo.Bandwidth),
			}
			intermediate = append(intermediate, library.MediaFile{Role: "video_stream", Path: chosenRel, Bytes: n, SHA256: hash})
			if !hasProtectedLocal {
				meta.Media = mergeMediaFiles(meta.Media, intermediate)
			}
			return nil
		}
		downloadAudio := func() error {
			if plan.Audio == nil {
				return nil
			}
			part.Audio = library.PartAudioInfo{Quality: plan.Audio.Quality, Name: plan.Audio.Name, SavedAs: mp4Rel}
			mainAudio := plan.Audio
			isHigh := plan.Audio.Quality == 30250 || plan.Audio.Quality == 30251
			if isHigh {
				rel := fmt.Sprintf("P%02d.audio-%d.m4a", localPage, plan.Audio.Quality)
				sideFull := filepath.Join(meta.ItemDir, rel)
				rawHighRel := storage.TempPrefix + fmt.Sprintf("P%02d.audio-%d.raw.m4s", localPage, plan.Audio.Quality)
				rawHighPath := filepath.Join(meta.ItemDir, rawHighRel)
				hasRawHigh := false
				if mediaIsValid(meta, rel) {
					if needs, nErr := NeedsAudioM4SDefragment(sideFull); nErr == nil && needs {
						if defragSum, dErr := DefragmentAudioM4SContext(ctx, sideFull, sideFull); dErr == nil {
							for i := range meta.Media {
								if meta.Media[i].Path == rel {
									meta.Media[i].Bytes = defragSum.FileBytes
									meta.Media[i].SHA256 = defragSum.SHA256
									break
								}
							}
						} else if isStorageError(dErr) || ctx.Err() != nil {
							return dErr
						}
					}
					for _, mf := range meta.Media {
						if mf.Path == rel {
							part.Audio.SavedAs = rel
							newMedia = append(newMedia, mf)
							break
						}
					}
				} else {
					if err := m.claimTaskFile(t, meta.ItemDir, rel, sideFull); err != nil {
						return err
					}
					m.setFileProgress(t, "audio", rel, "downloading", 0, 0, 0)
					rawN, rawHash, err := m.downloadStreamWithRefresh(ctx, plan.Audio.URLs, rawHighPath, t, audioURLsFor(*plan.Audio))
					if err != nil {
						if !upgrade && old.Audio.Quality == 0 && plan.FallbackAudio != nil && shouldFallbackBilibiliAudio(ctx, rawHighPath, err) {
							_ = os.Remove(rawHighPath)
							_ = os.Remove(rawHighPath + ".part")
							_ = os.Remove(sideFull + ".part")
							m.removeTempTaskProgress(t, rawHighRel)
							m.removeTempTaskProgress(t, rel)
							m.logf("INFO", "download audio fallback: site=bilibili task=%s page=P%02d from_audio=%d to_audio=%d",
								taskLogID(t), page.Page, plan.Audio.Quality, plan.FallbackAudio.Quality)
							isHigh = false
							mainAudio = plan.FallbackAudio
							part.Audio = library.PartAudioInfo{Quality: plan.FallbackAudio.Quality, Name: plan.FallbackAudio.Name, SavedAs: mp4Rel}
						} else {
							if isSiblingTaskFileOwnedError(err) {
								m.removeTempTaskProgress(t, rawHighRel)
							} else if hasProtectedLocal && !isPauseOrStopDownloadError(ctx, err) && !isStorageError(err) && taskOwnsRel(t, meta.ItemDir, rawHighRel) {
								m.removeProtectedTempFile(t, meta.ItemDir, rawHighRel)
								m.removeTempTaskProgress(t, rel)
							} else {
								if !isStorageError(err) && taskOwnsRel(t, meta.ItemDir, rawHighRel) {
									_ = os.Remove(rawHighPath)
								}
								m.markVideoDownloadInterrupted(ctx, t, "audio", rel, err)
							}
							return err
						}
					} else {
						m.setFileProgress(t, "audio", rel, "verifying", rawN, rawN, 0)
						sideSummary, dErr := DefragmentAudioM4SContext(ctx, rawHighPath, sideFull)
						if dErr != nil {
							_ = os.Remove(rawHighPath)
							_ = os.Remove(sideFull)
							m.setFileProgress(t, "audio", rel, "failed", 0, 0, 0)
							return dErr
						}
						hasRawHigh = true
						part.Audio.SavedAs = rel
						newMedia = append(newMedia, library.MediaFile{Role: "audio", Path: rel, Bytes: sideSummary.FileBytes, SHA256: sideSummary.SHA256})
						m.setFileProgress(t, "audio", rel, "completed", sideSummary.FileBytes, sideSummary.FileBytes, 0)
						if !hasProtectedLocal {
							meta.Media = mergeMediaFiles(meta.Media, newMedia)
						} else {
							protectedCreatedHigh = rel
						}
						if plan.FallbackAudio == nil {
							// Reuse rawHighPath directly as the DASH audio input for MuxDASHFilesContext
							// instead of failing MP4 creation when no standard AAC fallback exists.
							aPath = rawHighPath
							intermediate = append(intermediate, library.MediaFile{Role: "audio_stream", Path: rawHighRel, Bytes: rawN, SHA256: rawHash})
							if !hasProtectedLocal {
								meta.Media = mergeMediaFiles(meta.Media, intermediate)
							}
							clearMissing(&meta, fmt.Sprintf("P%02d.audio", localPage))
						} else {
							_ = os.Remove(rawHighPath)
						}
					}
				}
				if isHigh {
					if plan.FallbackAudio != nil {
						mainAudio = plan.FallbackAudio
					} else if hasRawHigh {
						mainAudio = nil
					} else {
						// Sidecar already existed on disk; download raw DASH stream to mux into MP4.
						mainAudio = plan.Audio
					}
				}
			} else if old.CID == page.CID && old.Audio.SavedAs != "" && old.Audio.SavedAs != old.File && mediaIsValid(meta, old.Audio.SavedAs) {
				// Preserve existing verified Hi-Res / Dolby sidecar audio monotonically!
				part.Audio = old.Audio
			}
			if mainAudio != nil {
				audioFloor := 0
				strictAudioFloor := false
				if upgrade && !isHigh && old.Audio.Quality > 0 {
					audioFloor = site.BilibiliEffectiveAudioFloor(old.Audio.Quality, opts, plan.Available)
					if !videoUpgraded {
						strictAudioFloor = true
					}
				}
				audioCandidates := buildBilibiliAudioCandidates(*mainAudio, plan.FallbackAudios, audioFloor, strictAudioFloor)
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
					legacyA := fmt.Sprintf("P%02d.audio-%d.m4s", localPage, cand.Quality)
					rel := storage.TempPrefix + legacyA
					m.adoptLegacyName(t, meta.ItemDir, legacyA, rel)
					candPath := filepath.Join(meta.ItemDir, rel)
					m.setFileProgress(t, "audio_stream", rel, "downloading", 0, 0, 0)
					gotN, gotHash, aErr := m.downloadStreamWithRefresh(ctx, cand.URLs, candPath, t, audioURLsFor(cand))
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
					m.removeTempTaskProgress(t, rel)
					m.logf("INFO", "download audio fallback: site=bilibili task=%s page=P%02d from_audio=%d to_audio=%d",
						taskLogID(t), page.Page, cand.Quality, nextCand.Quality)
				}
				if !audioDownloaded {
					retErr := selectBilibiliVideoFallbackError(firstAudioErr, lastAudioErr)
					if isSiblingTaskFileOwnedError(retErr) {
						m.removeTempTaskProgress(t, lastAudioRel)
					} else if hasProtectedLocal && !isPauseOrStopDownloadError(ctx, retErr) && !isStorageError(retErr) && isTempStagingPath(lastAudioRel) && taskOwnsRel(t, meta.ItemDir, lastAudioRel) {
						m.removeProtectedTempFile(t, meta.ItemDir, lastAudioRel)
					} else {
						m.markVideoDownloadInterrupted(ctx, t, "audio_stream", lastAudioRel, retErr)
					}
					return retErr
				}
				if !isHigh && part.Audio.SavedAs == mp4Rel {
					part.Audio.Quality = chosenAudio.Quality
					part.Audio.Name = chosenAudio.Name
				}
				intermediate = append(intermediate, library.MediaFile{Role: "audio_stream", Path: chosenAudioRel, Bytes: aN, SHA256: aHash})
				if !hasProtectedLocal {
					meta.Media = mergeMediaFiles(meta.Media, intermediate)
				}
				clearMissing(&meta, fmt.Sprintf("P%02d.audio", localPage))
			}
			return nil
		}
		// Audio-only upgrades (e.g. already-4K video upgrading 30232 -> 30280 or
		// Hi-Res/Dolby) validate and download audio first so a strictAudioFloor
		// failure exits fast without downloading multi-MB video streams first.
		if upgrade && !videoUpgraded && plan.Audio != nil {
			if err := downloadAudio(); err != nil {
				return err
			}
			if err := downloadVideo(); err != nil {
				return err
			}
		} else {
			if err := downloadVideo(); err != nil {
				return err
			}
			if err := downloadAudio(); err != nil {
				return err
			}
		}
		m.setFileProgress(t, "video", mp4Rel, "verifying", 0, 0, 0)
		protectedMuxStarted = true
		summary, err = MuxDASHFilesContext(ctx, vPath, aPath, mp4Path+".part")
		if err == nil {
			err = validateVideoOutput(summary, page.Duration, aPath != "")
		}
		if err != nil {
			m.setFileProgress(t, "video", mp4Rel, "failed", 0, 0, 0)
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		stagedReadyPath = mp4Path + ".part"
	} else {
		stageRel := mp4Rel + stageSuffix
		stagePath := mp4Path + stageSuffix
		m.setFileProgress(t, "video", mp4Rel, "downloading", 0, 0, 0)
		if _, _, err = m.downloadStreamWithRefresh(ctx, plan.Video.URLs, stagePath, t, videoURLsFor(plan.Video)); err != nil {
			if isSiblingTaskFileOwnedError(err) {
				m.removeTempTaskProgress(t, stageRel)
				return err
			}
			if hasProtectedLocal && !isPauseOrStopDownloadError(ctx, err) && !isStorageError(err) && taskOwnsRel(t, meta.ItemDir, stageRel) {
				m.removeProtectedTempFile(t, meta.ItemDir, stageRel)
				return err
			}
			if ctx.Err() == nil && !fileOrPartExists(stagePath) {
				m.removeTempTaskProgress(t, stageRel)
			}
			m.markVideoDownloadInterrupted(ctx, t, "video", mp4Rel, err)
			return err
		}
		m.setFileProgress(t, "video", mp4Rel, "verifying", 0, 0, 0)
		summary, err = EnsureSingleMP4Context(ctx, stagePath, float64(page.Duration))
		if err != nil {
			if ctx.Err() == nil {
				_ = os.Remove(stagePath)
				m.removeTempTaskProgress(t, stageRel)
				m.setFileProgress(t, "video", mp4Rel, "failed", 0, 0, 0)
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		stagedReadyPath = stagePath
		stageRelToClean = stageRel
	}

	backfillBilibiliPartVideoFromSummary(&part.Video, summary, plan.Mode != "dash")

	prevSnapshot := meta
	applyVerifiedHeaderUpdates()
	m.setFileProgress(t, "video", mp4Rel, "completed", summary.FileBytes, summary.FileBytes, 0)
	newMedia = append(newMedia, library.MediaFile{Role: "video", Path: mp4Rel, Bytes: summary.FileBytes, SHA256: summary.SHA256, Width: summary.Width, Height: summary.Height, Duration: int(math.Round(summary.DurationSec))})
	for _, media := range intermediate {
		meta.Media = withoutMedia(meta.Media, media.Path)
	}
	// Drop any previously registered intermediate streams for this page (both
	// legacy Pxx.* and current .trace-Pxx.* names from an earlier quality/codec).
	legacyPrefix := fmt.Sprintf("P%02d.", localPage)
	tempPrefix := storage.TempPrefix + legacyPrefix
	for _, media := range meta.Media {
		if (media.Role == "video_stream" || media.Role == "audio_stream") &&
			(strings.HasPrefix(media.Path, legacyPrefix) || strings.HasPrefix(media.Path, tempPrefix)) {
			intermediate = append(intermediate, media)
			meta.Media = withoutMedia(meta.Media, media.Path)
		}
	}
	meta.Media = mergeMediaFiles(meta.Media, newMedia)
	clearMissing(&meta, fmt.Sprintf("P%02d.media", localPage))
	if cfg.SaveDanmaku && !mediaIsValid(meta, part.Danmaku) {
		part.DanmakuState = "pending"
		addMissing(&meta, fmt.Sprintf("P%02d.danmaku.xml", localPage), "等待保存弹幕")
	}
	if cfg.SaveSubtitles && part.SubtitleState != "saved" {
		part.SubtitleState = "pending"
		addMissing(&meta, fmt.Sprintf("P%02d.subtitles", localPage), "等待保存字幕")
	}
	meta.Parts = mergePartRecords(meta.Parts, part)

	// Swap verified MP4 over live path via .trace-prev-* backup & rollback, and
	// register the validated MP4 before any extra request can fail or expire auth.
	if err := m.swapVerifiedFileInPlaceWithGuard(meta.ItemDir, prevSnapshot, mp4Rel, stagedReadyPath, func() error {
		return m.saveVideoManifest(t, &meta, false)
	}); err != nil {
		meta = prevSnapshot
		return err
	}
	protectedSwapped = true
	if stageRelToClean != "" {
		m.removeTempTaskProgress(t, stageRelToClean)
	}
	for _, media := range intermediate {
		_ = os.Remove(filepath.Join(meta.ItemDir, media.Path))
	}
	if hasProtectedLocal {
		if err := m.saveVideoCover(ctx, t, &meta, detail.Cover, cfg); err != nil {
			return err
		}
	}
	if upgrade {
		if _, dErr := m.defragmentLocalVideoSidecars(ctx, &meta); dErr != nil {
			if isStorageError(dErr) || ctx.Err() != nil {
				return dErr
			}
		}
	}
	chaptersOK, extraErr := m.saveVideoExtras(ctx, t, &meta, &part, cfg, detail.AID)
	meta.Parts = mergePartRecords(meta.Parts, part)
	if extraErr != nil {
		return extraErr
	}
	if outcome != nil {
		outcome.upgraded = upgrade
		outcome.availableDowngraded = plan.Available.Downgraded
	}
	stamp := allowStandardStamp && chaptersOK && allRemotePartsExtrasReady(meta, cfg, remoteCIDs)
	if upgrade {
		stamp = stamp && !anyPartAvailableDowngraded(meta.Parts) && !HasPendingBilibiliAudioSidecarDefrag(meta)
	}
	return m.saveVideoManifest(t, &meta, stamp)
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

func taskOwnsRel(t *Task, itemDir, rel string) bool {
	if t == nil || strings.TrimSpace(rel) == "" {
		return false
	}
	relID := taskFileIdentity(rel)
	sameTaskRoot := t.ItemDir == "" || sameTaskDir(t.ItemDir, itemDir)
	for _, f := range t.Files {
		fileRoot := t.ItemDir
		if f.ItemDir != "" {
			fileRoot = f.ItemDir
		}
		if fileRoot != "" && itemDir != "" && !sameTaskDir(fileRoot, itemDir) {
			continue
		}
		if !sameTaskRoot && f.ItemDir == "" {
			continue
		}
		if taskFileIdentity(f.Path) == relID && taskFileOwned(f) {
			return true
		}
	}
	if t.ProgressOwner != nil {
		ownerRelID := taskFileIdentity(t.ProgressPrefix + rel)
		for _, f := range t.ProgressOwner.Files {
			fileRoot := t.ProgressOwner.ItemDir
			if f.ItemDir != "" {
				fileRoot = f.ItemDir
			}
			if taskFileIdentity(f.Path) == ownerRelID && sameTaskDir(fileRoot, itemDir) && taskFileOwned(f) {
				return true
			}
		}
	}
	return false
}

func hasNonEmptyPartFile(finalPath string) bool {
	info, err := os.Stat(finalPath + ".part")
	return err == nil && !info.IsDir() && info.Size() > 0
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

func allPartsExtrasReady(meta library.ItemMetadata, cfg settings.DownloadSettings) bool {
	return allRemotePartsExtrasReady(meta, cfg, nil)
}

func allRemotePartsExtrasReady(meta library.ItemMetadata, cfg settings.DownloadSettings, remoteCIDs map[int64]bool) bool {
	if len(meta.Parts) == 0 {
		return false
	}
	if meta.RemotePartCount > 0 && len(meta.Parts) < meta.RemotePartCount {
		return false
	}
	for _, part := range meta.Parts {
		if len(remoteCIDs) > 0 && part.CID > 0 && !remoteCIDs[part.CID] {
			// DEC-102: Retained author-removed local part does not block stamping surviving remote parts.
			continue
		}
		if part.File == "" {
			return false
		}
		if !part.ChaptersChecked && len(part.Chapters) == 0 {
			return false
		}
		if cfg.SaveDanmaku && part.DanmakuState != "saved" {
			return false
		}
		if cfg.SaveSubtitles {
			if part.SubtitleState != "saved" {
				return false
			}
			if cfg.IncludeAI && !part.SubtitleIncludesAI {
				return false
			}
		} else if part.SubtitleState == "" || part.SubtitleState == "pending" {
			return false
		}
	}
	return true
}

func bilibiliDesiredAudioForConfig(avail library.PartAvailableInfo, cfg settings.DownloadSettings) int {
	desired := avail.BestAudio
	if desired == 30251 && !cfg.PreferLosslessAudio {
		if cfg.PreferDolbyAudio && avail.HasDolby {
			desired = 30250
		} else {
			desired = 30280
		}
	} else if desired == 30250 && !cfg.PreferDolbyAudio {
		desired = 30280
	}
	return desired
}

func bilibiliPartHasUpgradeAvailable(part library.VideoPartRecord, cfg settings.DownloadSettings) bool {
	if part.Available.BestVideo > 0 {
		capQn := targetQuality(cfg.VideoQuality)
		desiredVideo := site.BilibiliBestReturnedQnForCap(part.Available.BestVideo, part.Available.Returned, capQn)
		if desiredVideo > 0 && site.BilibiliCompareVideoQualityToTarget(
			part.Video.Quality, part.Video.Width, part.Video.Height,
			desiredVideo, part.Available.Returned,
		) < 0 {
			return true
		}
	}
	if part.Available.BestAudio > 0 {
		desiredAudio := bilibiliDesiredAudioForConfig(part.Available, cfg)
		if audioRank(desiredAudio) > audioRank(part.Audio.Quality) {
			return true
		}
	}
	return false
}

func anyPartAvailableDowngraded(parts []library.VideoPartRecord) bool {
	for _, part := range parts {
		if part.Available.Downgraded {
			return true
		}
	}
	return false
}

// HasPendingBilibiliAudioSidecarDefrag reports whether any locally recorded
// Hi-Res/Dolby audio sidecar on a Bilibili video item is missing, unreadable,
// or still requires lossless DASH .m4s defragmentation.
func HasPendingBilibiliAudioSidecarDefrag(meta library.ItemMetadata) bool {
	if strings.TrimSpace(meta.ItemDir) == "" {
		return false
	}
	seen := make(map[string]bool)
	var sidecarRels []string
	for _, part := range meta.Parts {
		rel := strings.TrimSpace(part.Audio.SavedAs)
		if rel != "" && rel != part.File && !seen[rel] {
			seen[rel] = true
			sidecarRels = append(sidecarRels, rel)
		}
	}
	for _, mf := range meta.Media {
		if mf.Role == "audio" && strings.TrimSpace(mf.Path) != "" && !seen[mf.Path] {
			seen[mf.Path] = true
			sidecarRels = append(sidecarRels, mf.Path)
		}
	}
	for _, rel := range sidecarRels {
		full, err := library.ResolveItemPath(meta.ItemDir, rel)
		if err != nil {
			return true
		}
		needs, err := NeedsAudioM4SDefragment(full)
		if err != nil || needs {
			return true
		}
	}
	return false
}

// defragmentLocalVideoSidecars checks all locally stored Hi-Res/Dolby sidecar
// .m4a files on meta and losslessly defragments any fragmented DASH .m4s files
// in place with zero network requests, updating their recorded size & SHA-256.
func (m *Manager) defragmentLocalVideoSidecars(ctx context.Context, meta *library.ItemMetadata) (bool, error) {
	if meta == nil || strings.TrimSpace(meta.ItemDir) == "" {
		return false, nil
	}
	seen := make(map[string]bool)
	var sidecarRels []string
	for _, part := range meta.Parts {
		rel := strings.TrimSpace(part.Audio.SavedAs)
		if rel != "" && rel != part.File && !seen[rel] {
			seen[rel] = true
			sidecarRels = append(sidecarRels, rel)
		}
	}
	for _, mf := range meta.Media {
		if mf.Role == "audio" && strings.TrimSpace(mf.Path) != "" && !seen[mf.Path] {
			seen[mf.Path] = true
			sidecarRels = append(sidecarRels, mf.Path)
		}
	}
	changed := false
	for _, rel := range sidecarRels {
		if err := ctx.Err(); err != nil {
			return changed, err
		}
		full, err := library.ResolveItemPath(meta.ItemDir, rel)
		if err != nil {
			continue
		}
		needs, nErr := NeedsAudioM4SDefragment(full)
		if nErr != nil || !needs {
			continue
		}
		summary, dErr := DefragmentAudioM4SContext(ctx, full, full)
		if dErr != nil {
			if isStorageError(dErr) || ctx.Err() != nil {
				return changed, dErr
			}
			continue
		}
		updatedMedia := false
		for i := range meta.Media {
			if meta.Media[i].Path == rel {
				meta.Media[i].Bytes = summary.FileBytes
				meta.Media[i].SHA256 = summary.SHA256
				updatedMedia = true
				break
			}
		}
		if !updatedMedia {
			meta.Media = mergeMediaFiles(meta.Media, []library.MediaFile{{
				Role:   "audio",
				Path:   rel,
				Bytes:  summary.FileBytes,
				SHA256: summary.SHA256,
			}})
		}
		changed = true
	}
	return changed, nil
}

func (m *Manager) saveVideoManifest(t *Task, meta *library.ItemMetadata, stampBiliStandard bool) error {
	meta.Status = "complete"
	meta.UpgradeAvailable, meta.UpgradeHint = false, ""
	for _, page := range meta.ExpectedPages {
		found := false
		for _, part := range meta.Parts {
			if part.Page == page && part.File != "" {
				found = true
			}
		}
		if !found {
			meta.Status = "partial"
		}
	}
	if len(meta.Missing) > 0 {
		meta.Status = "partial"
	}
	m.mu.Lock()
	dlCfg := m.dlSettings
	m.mu.Unlock()
	for _, part := range meta.Parts {
		if bilibiliPartHasUpgradeAvailable(part, dlCfg) {
			meta.UpgradeAvailable, meta.UpgradeHint = true, "当前缓存低于站点可提供的最高档"
			break
		}
	}
	stampCacheStandardAndAssets(meta, 0, 0, bilibiliVideoAssetIDsFromParts(meta.Parts))
	if stampBiliStandard && meta.Status == "complete" && len(meta.Missing) == 0 && meta.CacheStandardVersion < library.BilibiliVideoStandardVersion {
		meta.CacheStandardVersion = library.BilibiliVideoStandardVersion
	}
	saved, err := m.lib.SaveItem(meta.ItemDir, *meta)
	if err != nil {
		return err
	}
	*meta = saved
	t.ItemKey = saved.ItemKey
	_ = m.saveRunningTaskProgress(*t)
	return nil
}

func (m *Manager) saveVideoExtras(ctx context.Context, t *Task, meta *library.ItemMetadata, part *library.VideoPartRecord, cfg settings.DownloadSettings, aid int64) (bool, error) {
	prefix := fmt.Sprintf("P%02d", part.Page)
	dmRel := prefix + ".danmaku.xml"
	if !cfg.SaveDanmaku {
		part.DanmakuState = "skipped"
		clearMissing(meta, dmRel)
		m.setFileProgress(t, "danmaku", dmRel, "skipped", 0, 0, 0)
	} else if !mediaIsValid(*meta, part.Danmaku) {
		m.setFileProgress(t, "danmaku", dmRel, "downloading", 0, 0, 0)
		raw, err := m.client.DanmakuXMLWithOptions(ctx, part.CID, part.Duration, site.DanmakuOptions{BVID: meta.RawID, AID: aid})
		if err != nil {
			part.DanmakuState = "missing"
			m.setFileProgress(t, "danmaku", dmRel, "failed", 0, 0, 0)
			addMissing(meta, dmRel, "弹幕保存失败 ("+site.KindOf(err)+")")
			if isStopError(err) || ctx.Err() != nil {
				return false, err
			}
		} else {
			if err := m.writeExtra(ctx, t, meta, "danmaku", dmRel, raw); err != nil {
				return false, err
			}
			part.Danmaku, part.DanmakuState = dmRel, "saved"
			clearMissing(meta, dmRel)
		}
	} else {
		part.DanmakuState = "saved"
		clearMissing(meta, dmRel)
	}

	// Chapters (view_points) are always fetched on fresh parts or manifests below
	// BilibiliVideoStandardVersion even when cfg.SaveSubtitles is false (DEC-096).
	// Parts that already succeeded player/wbi/v2 (ChaptersChecked) skip redundant requests.
	freshPart := part.SubtitleState == "" || part.SubtitleState == "pending"
	needChapters := !part.ChaptersChecked && len(part.Chapters) == 0 && (freshPart || meta.CacheStandardVersion < library.BilibiliVideoStandardVersion)

	needsSubtitles := false
	if !cfg.SaveSubtitles {
		part.SubtitleState = "skipped"
		clearSubtitleMissing(meta, prefix)
		m.setFileProgress(t, "subtitle", prefix+".subtitles", "skipped", 0, 0, 0)
	} else {
		needsSubtitles = part.SubtitleState != "saved"
		if cfg.IncludeAI && !part.SubtitleIncludesAI {
			needsSubtitles = true
		}
		for _, missing := range meta.Missing {
			if subtitleMissingFor(missing, prefix) {
				needsSubtitles = true
			}
		}
		for _, rel := range part.Subtitles {
			if !mediaIsValid(*meta, rel) {
				needsSubtitles = true
			}
		}
	}

	if !needsSubtitles && !needChapters {
		return true, nil
	}

	var savedLanguages []string
	if needsSubtitles {
		for _, track := range part.SubtitleTracks {
			if mediaIsValid(*meta, track.VTT) && mediaIsValid(*meta, track.SRT) {
				savedLanguages = append(savedLanguages, track.Language)
			}
		}
	}
	extras, err := m.client.MissingSubtitlesAndChapters(ctx, meta.RawID, part.CID, cfg.IncludeAI, savedLanguages, needsSubtitles)
	if len(extras.Chapters) > 0 {
		part.Chapters = convertVideoChapters(extras.Chapters)
	}

	if !needsSubtitles {
		if err != nil {
			if isStopError(err) || ctx.Err() != nil {
				return false, err
			}
			return false, nil
		}
		part.ChaptersChecked = true
		return true, nil
	}

	tracks := extras.Subtitles
	clearSubtitleMissing(meta, prefix)
	for _, track := range tracks {
		lang := library.SanitizeFileName(track.Lan)
		if lang == "" {
			lang = "und"
		}
		if track.ErrorKind != "" {
			addMissing(meta, prefix+"."+lang+".subtitles", "字幕保存失败 ("+track.ErrorKind+")")
			continue
		}
		vtt, srt := prefix+"."+lang+".vtt", prefix+"."+lang+".srt"
		for _, file := range []struct {
			rel  string
			data []byte
		}{{vtt, track.VTT}, {srt, track.SRT}} {
			if err := m.writeExtra(ctx, t, meta, "subtitle", file.rel, file.data); err != nil {
				addMissing(meta, file.rel, "字幕写入失败")
				return false, err
			}
			if !containsString(part.Subtitles, file.rel) {
				part.Subtitles = append(part.Subtitles, file.rel)
			}
		}
		info := library.PartSubtitleInfo{Language: track.Lan, Name: track.LanDoc, AI: track.AI, VTT: vtt, SRT: srt}
		replaced := false
		for i := range part.SubtitleTracks {
			if part.SubtitleTracks[i].Language == track.Lan {
				part.SubtitleTracks[i], replaced = info, true
			}
		}
		if !replaced {
			part.SubtitleTracks = append(part.SubtitleTracks, info)
		}
	}
	part.SubtitleState = "saved"
	chaptersOK := err == nil
	if err == nil {
		part.ChaptersChecked = true
	}
	if err != nil {
		addMissing(meta, prefix+".subtitles", "字幕列表或下载失败 ("+site.KindOf(err)+")")
		part.SubtitleState = "missing"
		if isStopError(err) || ctx.Err() != nil {
			return false, err
		}
	}
	for _, missing := range meta.Missing {
		if subtitleMissingFor(missing, prefix) {
			part.SubtitleState = "missing"
		}
	}
	if part.SubtitleState == "saved" && err == nil {
		if cfg.IncludeAI {
			part.SubtitleIncludesAI = true
		}
	}
	return chaptersOK, nil
}

func convertVideoChapters(in []site.VideoChapter) []library.VideoChapter {
	if len(in) == 0 {
		return nil
	}
	out := make([]library.VideoChapter, 0, len(in))
	for _, ch := range in {
		title := strings.TrimSpace(ch.Title)
		if title == "" || ch.FromSec < 0 || ch.ToSec <= ch.FromSec {
			continue
		}
		out = append(out, library.VideoChapter{
			FromSec: ch.FromSec,
			ToSec:   ch.ToSec,
			Title:   title,
		})
	}
	return out
}

func (m *Manager) writeExtra(ctx context.Context, t *Task, meta *library.ItemMetadata, role, rel string, raw []byte) error {
	full, err := library.ResolveItemPath(meta.ItemDir, rel)
	if err != nil {
		return err
	}
	if err := m.claimTaskFile(t, meta.ItemDir, rel, full); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.setFileProgress(t, role, rel, "verifying", 0, int64(len(raw)), 0)
	if err := storage.WriteFileAtomic(full+".part", raw, 0600); err != nil {
		m.setFileProgress(t, role, rel, "failed", 0, int64(len(raw)), 0)
		return err
	}
	if err := os.Rename(full+".part", full); err != nil {
		return err
	}
	hash := sha256.Sum256(raw)
	meta.Media = mergeMediaFiles(meta.Media, []library.MediaFile{{Role: role, Path: rel, Bytes: int64(len(raw)), SHA256: hex.EncodeToString(hash[:])}})
	m.setFileProgress(t, role, rel, "completed", int64(len(raw)), int64(len(raw)), 0)
	return m.saveRunningTaskProgress(*t)
}

func (m *Manager) executeSupplementTask(ctx context.Context, t *Task) error {
	unlock, err := m.lockItem(ctx, t.TargetID)
	if err != nil {
		return err
	}
	defer unlock()
	meta, ok, err := m.lib.GetItem(t.TargetID)
	if err != nil {
		return err
	}
	if !ok {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "需要先缓存视频再补存弹幕和字幕"}
	}
	t.ItemDir, t.ItemKey = meta.ItemDir, meta.ItemKey

	storedMode, selectedPages := m.taskResolutionAndPages(t.TaskID)
	mode := effectiveConflictResolution(ctx, t.ConflictResolution, storedMode)

	// Reuse pre-fetched VideoDetail passed by queue probe when available so
	// supplement avoids duplicate VideoDetail requests (DEC-096).
	var detailCover string
	var detailAID int64
	var remoteCIDs map[int64]bool
	if preDetail, hasPre := m.takeSupplementDetail(t.TaskID); hasPre && len(preDetail.Pages) > 0 {
		meta.RemotePartCount = len(preDetail.Pages)
		detailCover = preDetail.Cover
		detailAID = preDetail.AID
		remoteCIDs = make(map[int64]bool, len(preDetail.Pages))
		for _, rp := range preDetail.Pages {
			if rp.CID > 0 {
				remoteCIDs[rp.CID] = true
			}
		}
		if len(preDetail.Links) > 0 {
			meta.Links = buildSiteItemLinks(preDetail.Links, meta.Links)
		}
		library.RecordTextHistoryOnUpdate(&meta, preDetail.Title, preDetail.Desc, "video_supplement", time.Now().UTC())
	} else if detail, dErr := m.client.VideoDetail(ctx, meta.RawID); dErr != nil {
		if localHasProtectedContent(meta) && isDegradedSiteError(dErr) {
			return wrapRemoteDegraded(dErr)
		}
		if isStopError(dErr) || ctx.Err() != nil {
			return dErr
		}
	} else {
		if len(detail.Pages) > 0 {
			meta.RemotePartCount = len(detail.Pages)
			remoteCIDs = make(map[int64]bool, len(detail.Pages))
			for _, rp := range detail.Pages {
				if rp.CID > 0 {
					remoteCIDs[rp.CID] = true
				}
			}
		}
		if len(detail.Links) > 0 {
			meta.Links = buildSiteItemLinks(detail.Links, meta.Links)
		}
		detailCover = detail.Cover
		detailAID = detail.AID
		if localHasProtectedContent(meta) {
			if mode == ConflictResolveKeepBoth || mode == ConflictResolveUseRemote {
				return m.executeBilibiliVideoConflictReplace(ctx, t, detail, meta, mode, selectedPages)
			}
			notice, isConflict, degErr := classifyBilibiliVideoVsLocal(meta, detail, t)
			if degErr != nil {
				return degErr
			}
			if isConflict {
				detailCopy := detail
				notice.PrefetchedVideo = &detailCopy
				m.emitConflict(notice)
				return ErrConflictDetected
			}
		}
		library.RecordTextHistoryOnUpdate(&meta, detail.Title, detail.Desc, "video_supplement", time.Now().UTC())
	}

	defer func() {
		if len(meta.Missing) > 0 {
			t.Status = "partial"
		}
	}()
	m.mu.Lock()
	cfg := m.dlSettings
	m.mu.Unlock()
	if _, dErr := m.defragmentLocalVideoSidecars(ctx, &meta); dErr != nil {
		if isStorageError(dErr) || ctx.Err() != nil {
			return dErr
		}
	}
	if cfg.SaveCover && strings.TrimSpace(detailCover) != "" {
		if err := m.saveVideoCover(ctx, t, &meta, detailCover, cfg); err != nil {
			return err
		}
	}
	allChaptersOK := len(meta.Parts) > 0
	for i := range meta.Parts {
		if meta.Parts[i].CID <= 0 {
			continue
		}
		if len(remoteCIDs) > 0 && !remoteCIDs[meta.Parts[i].CID] {
			// DEC-102: Skip author-removed local part without sending site requests.
			continue
		}
		chaptersOK, err := m.saveVideoExtras(ctx, t, &meta, &meta.Parts[i], cfg, detailAID)
		allChaptersOK = allChaptersOK && chaptersOK
		if saveErr := m.saveVideoManifest(t, &meta, false); saveErr != nil {
			return saveErr
		}
		if err != nil {
			return err
		}
	}
	allSaved := true
	for _, part := range meta.Parts {
		if len(remoteCIDs) > 0 && part.CID > 0 && !remoteCIDs[part.CID] {
			continue
		}
		allSaved = allSaved && (part.SubtitleState == "saved" || part.SubtitleState == "skipped")
	}
	if allSaved {
		clearMissing(&meta, "subtitles")
	}
	stampV3 := allChaptersOK && allSaved && len(meta.Missing) == 0 && allRemotePartsExtrasReady(meta, cfg, remoteCIDs) && !anyPartAvailableDowngraded(meta.Parts) && !HasPendingBilibiliAudioSidecarDefrag(meta)
	// Do NOT stamp RecheckedAt or UpgradeCheckedAt here (#298): supplement only
	// fetches danmaku/subtitles/chapters/cover and never probes PlayURL streams.
	// Gate C's 7-day cooldown must apply only to genuine quality recheck outcomes.
	return m.saveVideoManifest(t, &meta, stampV3)
}

func (m *Manager) executeUpgradeTask(ctx context.Context, t *Task) error {
	meta, ok, err := m.lib.GetItem(t.TargetID)
	if err != nil {
		return err
	}
	if !ok {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "要升级的视频不在媒体库中"}
	}
	t.ItemDir, t.ItemKey = meta.ItemDir, meta.ItemKey

	storedMode, selectedPages := m.taskResolutionAndPages(t.TaskID)
	mode := effectiveConflictResolution(ctx, t.ConflictResolution, storedMode)
	if mode == ConflictResolveKeepBoth || mode == ConflictResolveUseRemote {
		unlock, err := m.lockItem(ctx, t.TargetID)
		if err != nil {
			return err
		}
		defer unlock()
		detail, dErr := m.client.VideoDetail(ctx, meta.RawID)
		if dErr != nil {
			if localHasProtectedContent(meta) && isDegradedSiteError(dErr) {
				return wrapRemoteDegraded(dErr)
			}
			return dErr
		}
		return m.executeBilibiliVideoConflictReplace(ctx, t, detail, meta, mode, selectedPages)
	}

	var prefetchedDetail *site.VideoDetail
	var remoteCIDs map[int64]bool
	if len(meta.Parts) > 0 {
		detail, dErr := m.client.VideoDetail(ctx, meta.RawID)
		if dErr != nil {
			if localHasProtectedContent(meta) && isDegradedSiteError(dErr) {
				return wrapRemoteDegraded(dErr)
			}
			return dErr
		}
		if localHasProtectedContent(meta) {
			notice, isConflict, degErr := classifyBilibiliVideoVsLocal(meta, detail, t)
			if degErr != nil {
				return degErr
			}
			if isConflict {
				detailCopy := detail
				notice.PrefetchedVideo = &detailCopy
				m.emitConflict(notice)
				return ErrConflictDetected
			}
		}
		remoteCIDs = make(map[int64]bool, len(detail.Pages))
		for _, rp := range detail.Pages {
			if rp.CID > 0 {
				remoteCIDs[rp.CID] = true
			}
		}
		prefetchedDetail = &detail
	}

	// DEC-102: Only upgrade parts still present on remote; retain author-removed local parts untouched.
	partsToUpgrade := make([]library.VideoPartRecord, 0, len(meta.Parts))
	for _, part := range meta.Parts {
		if len(remoteCIDs) > 0 && part.CID > 0 && !remoteCIDs[part.CID] {
			continue
		}
		partsToUpgrade = append(partsToUpgrade, part)
	}

	var (
		upgradedCount    int
		anyPartDowngrade bool
		anyPartPartial   bool
		firstDegradedErr error
		degradedReasons  []qualityDowngradeReason
	)
	for i, part := range partsToUpgrade {
		child := Task{Site: "bilibili", Kind: "video", TargetID: meta.RawID, CID: part.CID, Page: part.Page, Source: t.Source, ConflictResolution: mode, LinkedVideo: !meta.DirectCached, ProgressOwner: t, Attempts: t.Attempts}
		var outcome partCacheOutcome
		allowStamp := (i == len(partsToUpgrade)-1) && !anyPartDowngrade
		if err := m.cacheVideoPartWithDetail(ctx, &child, true, allowStamp, &outcome, prefetchedDetail); err != nil {
			t.Attempts = child.Attempts
			if child.QualityHint != "" && t.QualityHint == "" {
				t.QualityHint = child.QualityHint
			}
			if outcome.partDegraded && errors.Is(err, ErrRemoteDegradedRefused) {
				anyPartDowngrade = true
				if outcome.degradedReason != nil {
					degradedReasons = append(degradedReasons, *outcome.degradedReason)
				}
				if firstDegradedErr == nil {
					firstDegradedErr = err
				}
				continue
			}
			return err
		}
		t.Attempts = child.Attempts
		if child.QualityHint != "" && t.QualityHint == "" {
			t.QualityHint = child.QualityHint
		}
		if outcome.upgraded {
			upgradedCount++
		}
		if outcome.availableDowngraded {
			anyPartDowngrade = true
		}
		if child.Status == "partial" {
			anyPartPartial = true
		}
	}
	if upgradedCount == 0 && len(degradedReasons) > 0 {
		return wrapRemoteDegraded(&site.Error{
			Site:    site.Bilibili,
			Kind:    site.ErrKindUnavailable,
			Message: formatQualityDowngradesMessage(degradedReasons, "旧文件已保留"),
		})
	}
	if upgradedCount == 0 && firstDegradedErr != nil {
		return firstDegradedErr
	}
	if anyPartPartial {
		t.Status = "partial"
	}
	return nil
}

func validateVideoOutput(summary MuxTrackSummary, duration int, audio bool) error {
	videoFound := hasTrackHandler(summary.Handlers, "vide")
	audioFound := hasTrackHandler(summary.Handlers, "soun")
	reason := ""
	switch {
	case !videoFound:
		reason = "合并后的 MP4 没有视频轨"
	case audio && !audioFound:
		reason = "合并后的 MP4 没有音频轨"
	case !summary.MoovBeforeMdat:
		reason = "合并后的 MP4 布局不对：moov 未位于 mdat 之前或仍包含分片结构"
	case !summary.HasElst:
		reason = "合并后的 MP4 结构不对：缺少 elst 编辑列表"
	case summary.DurationSec <= 0:
		reason = "合并后的 MP4 时长为 0"
	case audio && trackLengthsDisagree(summary) && !summary.ShortAudioVerified:
		reason = formatTrackLengthsDisagreeReason(summary, false)
	default:
		checkDur := summary.DurationSec
		if summary.VideoDurSec > 0 {
			checkDur = summary.VideoDurSec
		}
		reason = durationMismatch(checkDur, float64(duration))
	}
	if reason != "" {
		return &MP4ValidationError{Reason: reason + "，已保留旧文件和中间流"}
	}
	return nil
}

func availableRecord(plan site.PlayPlan) library.PartAvailableInfo {
	a := plan.Available
	probedAt := strings.TrimSpace(a.ProbedAt)
	if probedAt == "" {
		probedAt = time.Now().UTC().Format(time.RFC3339)
	}
	return library.PartAvailableInfo{AcceptQuality: a.AcceptQuality, Formats: a.Formats, Returned: a.Returned, BestVideo: a.BestVideo, BestAudio: a.BestAudio, HasDolby: a.HasDolby, HasFlac: a.HasFlac, ProbedAt: probedAt, Downgraded: a.Downgraded, DowngradeHint: a.DowngradeHint}
}

func mediaIsValid(meta library.ItemMetadata, rel string) bool {
	if rel == "" {
		return false
	}
	for _, file := range meta.Media {
		if file.Path == rel {
			return library.VerifyMediaFile(meta.ItemDir, file, true)
		}
	}
	return false
}
func containsPage(pages []int, page int) bool {
	for _, value := range pages {
		if value == page {
			return true
		}
	}
	return false
}
func containsString(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
func withoutMedia(files []library.MediaFile, path string) []library.MediaFile {
	var result []library.MediaFile
	for _, file := range files {
		if file.Path != path {
			result = append(result, file)
		}
	}
	return result
}
func addMissing(meta *library.ItemMetadata, item, reason string) {
	clearMissing(meta, item)
	meta.Missing = append(meta.Missing, library.MissingRecord{Item: item, Reason: reason})
}
func clearMissing(meta *library.ItemMetadata, item string) {
	var keep []library.MissingRecord
	for _, missing := range meta.Missing {
		if missing.Item != item {
			keep = append(keep, missing)
		}
	}
	meta.Missing = keep
}
func subtitleMissingFor(missing library.MissingRecord, prefix string) bool {
	return strings.HasPrefix(missing.Item, prefix+".") && (strings.Contains(missing.Item, "subtitle") || strings.HasSuffix(missing.Item, ".vtt") || strings.HasSuffix(missing.Item, ".srt")) || missing.Item == "subtitles" && strings.HasPrefix(missing.Reason, prefix)
}
func clearSubtitleMissing(meta *library.ItemMetadata, prefix string) {
	var keep []library.MissingRecord
	for _, missing := range meta.Missing {
		if !subtitleMissingFor(missing, prefix) {
			keep = append(keep, missing)
		}
	}
	meta.Missing = keep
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
