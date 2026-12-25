package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

func (m *Manager) executeDynamicTask(ctx context.Context, t *Task) (result error) {
	unlock, err := m.lockItem(ctx, "dynamic:"+t.TargetID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	storedMode, _ := m.taskResolutionAndPages(t.TaskID)
	mode := effectiveConflictResolution(ctx, t.ConflictResolution, storedMode)
	forceOverwrite := effectiveForceOverwrite(ctx, t.Source, t.ForceOverwrite, m.taskForceOverwrite(t.TaskID))

	previous, exists, err := m.lib.GetItem("dynamic:" + t.TargetID)
	if err != nil {
		return err
	}
	if exists && previous.ItemDir != "" {
		_, _ = m.recoverItemSwapLocked(previous.ItemDir, previous)
		previous, exists, err = m.lib.GetItem("dynamic:" + t.TargetID)
		if err != nil {
			return err
		}
	}
	hasProtectedLocal := exists && localHasProtectedContent(previous)

	dyn, reusedDyn := m.takeTaskDynamicItem(t.TaskID)
	if !reusedDyn {
		if m.client == nil {
			return m.requireBiliAuth("download:dynamic")
		}
		dyn, err = m.client.DynamicDetail(ctx, t.TargetID)
		if err != nil {
			if hasProtectedLocal && isDegradedSiteError(err) {
				return wrapRemoteDegraded(err)
			}
			return err
		}
	}
	if dyn.Blocked {
		msg := strings.TrimSpace(dyn.BlockedHint)
		if msg == "" {
			msg = "充电专属动态：当前登录账号未开通该 UP 主充电权益，暂不支持缓存"
		}
		blockedErr := &site.Error{
			Site:     site.Bilibili,
			Kind:     site.ErrKindForbidden,
			Endpoint: "/x/polymer/web-dynamic/v1/detail",
			Message:  msg,
		}
		if hasProtectedLocal {
			return wrapRemoteDegraded(blockedErr)
		}
		return blockedErr
	}
	if strings.EqualFold(strings.TrimSpace(dyn.Type), "DYNAMIC_TYPE_LIVE_RCMD") {
		return &site.Error{
			Site:        site.Bilibili,
			Kind:        site.ErrKindUnsupportedLink,
			Unsupported: true,
			Endpoint:    "/x/polymer/web-dynamic/v1/detail",
			Message:     "直播推送动态不支持作为内容缓存",
		}
	}

	forward := dyn.Origin != nil || strings.EqualFold(dyn.Type, "DYNAMIC_TYPE_FORWARD")
	for origin := dyn.Origin; origin != nil; origin = origin.Origin {
		dyn.Images = append(dyn.Images, origin.Images...)
		dyn.Videos = append(dyn.Videos, origin.Videos...)
	}
	// A forward's parse already copies the origin's media when the forward has
	// none of its own; keep each image and video once.
	dyn.Images = dedupeDynamicImages(dyn.Images)
	dyn.Videos = dedupeDynamicVideos(dyn.Videos)
	t.Title = dyn.Title
	t.Mid = dyn.Author.Mid
	t.AuthorName = dyn.Author.Name
	t.AuthorFace = dyn.Author.Face

	cacheRoot := m.lib.CacheDir()
	// Forwards and what they carry live in the forwarder's own forwards/
	// folder, apart from their own posts (DEC-056).
	typeDir := "dynamics"
	if forward {
		typeDir = "forwards"
	}
	authorDir := filepath.Join(cacheRoot, "bilibili", strconv.FormatInt(dyn.Author.Mid, 10))
	itemDir, err := library.EnsureWithinRoot(cacheRoot, filepath.Join(authorDir, typeDir, dyn.ID))
	if err != nil {
		return err
	}
	if exists && previous.ItemDir != "" {
		itemDir = previous.ItemDir
	} else if t.ItemDir != "" {
		checked, dirErr := library.EnsureWithinRoot(cacheRoot, t.ItemDir)
		if dirErr != nil {
			return dirErr
		}
		itemDir = checked
	}
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		return err
	}
	t.ItemDir = itemDir
	t.ItemKey = library.CanonicalItemKey("bilibili", "dynamic", dyn.ID)

	var videoRefs []string
	var dynAssets []string
	for _, video := range dyn.Videos {
		if video.BVID != "" {
			videoRefs = append(videoRefs, "video:"+video.BVID)
			if tok := library.SanitizeMediaToken(video.BVID); tok != "" {
				dynAssets = append(dynAssets, tok)
			}
		}
	}
	for _, img := range dyn.Images {
		if tok := cleanBilibiliImageIdentity(img.URL); tok != "" {
			dynAssets = append(dynAssets, tok)
		}
	}

	if hasProtectedLocal {
		notice, isConflict, degErr := classifyBilibiliDynamicVsLocal(previous, dyn, videoRefs, t)
		if degErr != nil {
			return degErr
		}
		if isConflict && !forceOverwrite && mode != ConflictResolveKeepBoth && mode != ConflictResolveUseRemote {
			dynCopy := dyn
			notice.PrefetchedDynamic = &dynCopy
			m.emitConflict(notice)
			return ErrConflictDetected
		}
		effectiveMode := mode
		if forceOverwrite && effectiveMode == "" {
			effectiveMode = ConflictResolveUseRemote
		}
		return m.executeBilibiliDynamicStaged(ctx, t, dyn, previous, itemDir, authorDir, cacheRoot, forward, videoRefs, dynAssets, effectiveMode, isConflict)
	}

	for idx, img := range dyn.Images {
		ext := guessImageExt(img.URL)
		relName := fmt.Sprintf("images/%02d%s", idx+1, ext)
		m.setFileProgress(t, "image", relName, "waiting", 0, 0, 0)
		if img.LiveURL != "" {
			m.setFileProgress(t, "motion", motionRelName(idx, img.LiveURL), "waiting", 0, 0, 0)
		}
	}
	m.persistTaskProgress(*t)

	var mediaFiles []library.MediaFile
	var partialErrors []string
	var imageFailure error
	finalSaved := false
	defer func() {
		if result == nil || finalSaved {
			return
		}
		// An interruption must retain already completed files and their hashes.
		missing := []library.MissingRecord{{Item: "dynamic", Reason: "动态缓存尚未完成 (" + site.KindOf(result) + ")"}}
		meta := library.ItemMetadata{Version: 1, ID: "dynamic:" + dyn.ID, Site: "bilibili", Kind: "dynamic", Status: "partial", Title: dyn.Title, Text: dyn.Text, DynamicType: dyn.Type, TypeLabel: dyn.TypeLabel, URL: dyn.CanonicalURL, PubTs: dyn.PubTs, CachedAt: previous.CachedAt, Author: library.ItemAuthor{Mid: dyn.Author.Mid, Name: dyn.Author.Name, Face: dyn.Author.Face}, Media: mergeMediaFiles(previous.Media, mediaFiles), Videos: videoRefs, Links: buildSiteItemLinks(dyn.Links, previous.Links), Card: buildSiteItemRichCard(dyn.Card, previous.Card), Missing: missing}
		if _, err := m.lib.SaveItem(itemDir, meta); err != nil {
			result = err
		}
	}()

	// Save orig.json snapshot if this dynamic is a forward post (data-and-cache.md §2.1 & §2.3).
	if dyn.Origin != nil {
		origBytes, mErr := json.MarshalIndent(dyn.Origin, "", "  ")
		if mErr != nil {
			return mErr
		}
		origPath := filepath.Join(itemDir, "orig.json")
		if err := m.claimTaskFile(t, itemDir, "orig.json", origPath); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := storage.WriteFileAtomic(origPath, origBytes, 0o600); err != nil {
			return err
		}
		sum := sha256.Sum256(origBytes)
		mediaFiles = append(mediaFiles, library.MediaFile{
			Role:   "snapshot",
			Path:   "orig.json",
			Bytes:  int64(len(origBytes)),
			SHA256: hex.EncodeToString(sum[:]),
		})
	}

	for idx, img := range dyn.Images {
		imgURL := site.NormalizeBilibiliImageURL(img.URL)
		ext := guessImageExt(imgURL)
		isGIFSlot := strings.EqualFold(ext, ".gif")
		relStem := fmt.Sprintf("images/%02d", idx+1)
		relName := relStem + ext
		var existingImg *library.MediaFile
		// Existing manifests retain their registered names and location.
		if exists {
			cleanTarget := BilibiliDynamicImageKey(imgURL)
			for i := range previous.Media {
				media := previous.Media[i]
				if media.Role == "image" && (BilibiliDynamicImageKey(media.Source) == cleanTarget || strings.HasPrefix(media.Path, relStem+".")) {
					cp := media
					existingImg = &cp
					relName = media.Path
					break
				}
			}
		}

		var upgradeTarget *bilibiliImageUpgradeTarget
		if existingImg != nil && mediaIsValid(previous, existingImg.Path) {
			if oldFull, rErr := library.ResolveItemPath(itemDir, existingImg.Path); rErr == nil {
				slotIsGIF := isGIFSlot || existingImg.GIF || site.URLExplicitlyNamesGIFImage(existingImg.Source)
				isSuspectedPH := site.LooksLikeExpiredPlaceholderImageFileForSite(site.Bilibili, oldFull, firstNonEmptyStr(imgURL, existingImg.Source), img.Width, img.Height, slotIsGIF)
				shouldUpgrade := !isSuspectedPH && ShouldUpgradeLocalImageSlot(
					oldFull,
					existingImg.Path,
					existingImg.Source,
					existingImg.Width,
					existingImg.Height,
					[]string{imgURL},
					img.Width,
					img.Height,
					ImageSlotUpgradeOptions{
						LocalCacheStandardVersion:  previous.CacheStandardVersion,
						TargetCacheStandardVersion: library.BilibiliDynamicStandardVersion,
						UpgradeCandidate: func(localPath, localSource string) bool {
							return BilibiliImageSlotNeedsUpgrade(itemDir, localPath, localSource)
						},
					},
				)
				if shouldUpgrade {
					upgradeTarget = &bilibiliImageUpgradeTarget{
						localFull: oldFull,
						localW:    existingImg.Width,
						localH:    existingImg.Height,
					}
				}
			}
		}

		savedStill, dlErr := m.downloadBilibiliImageStagedWithUpgrade(ctx, t, itemDir, previous, exists, "image", relName, imgURL, img.Width, img.Height, isGIFSlot, upgradeTarget)
		if dlErr != nil {
			if upgradeTarget != nil && existingImg != nil && !isStopError(dlErr) && !isStorageError(dlErr) && ctx.Err() == nil {
				kept := *existingImg
				savedStill = &kept
				m.setFileProgress(t, "image", kept.Path, "completed", kept.Bytes, kept.Bytes, 0)
			} else {
				if isStopError(dlErr) || isStorageError(dlErr) || ctx.Err() != nil {
					return dlErr
				}
				if imageFailure == nil {
					imageFailure = dlErr
				}
				partialErrors = append(partialErrors, fmt.Sprintf("img_%02d: %v", idx+1, dlErr))
				continue
			}
		} else if existingImg != nil && existingImg.Path != savedStill.Path {
			if oldFull, rErr := library.ResolveItemPath(itemDir, existingImg.Path); rErr == nil {
				_ = os.Remove(oldFull)
			}
		}
		still := *savedStill
		motion, err := m.cacheLiveMotion(ctx, t, itemDir, previous, exists, idx, img.LiveURL, &partialErrors)
		if err != nil {
			return err
		}
		if motion != nil {
			still.Motion = motion.Path
			mediaFiles = append(mediaFiles, *motion)
		}
		mediaFiles = append(mediaFiles, still)
	}

	for _, v := range dyn.Videos {
		if v.BVID == "" || !t.CacheLinkedVideos || m.skipTextMedia(library.CanonicalItemKey("bilibili", "video", v.BVID)) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.client == nil {
			return m.requireBiliAuth("download:video")
		}
		detail, err := m.client.VideoDetail(ctx, v.BVID)
		if err != nil {
			return err
		}
		if detail.IsUpowerLocked() {
			partialErrors = append(partialErrors, fmt.Sprintf("video %s: %s", v.BVID, site.UpowerLockedMessage))
			continue
		}
		for _, page := range detail.Pages {
			if err := ctx.Err(); err != nil {
				return err
			}
			if sib, hasSib, sibErr := m.findSiblingNonTerminalVideoTask(t.TaskID, v.BVID, page.CID); sibErr != nil {
				return sibErr
			} else if hasSib {
				m.logf("INFO", "download linked video skipped: site=bilibili task=%s sibling=%s status=%s page=P%02d",
					taskLogID(t), sib.TaskID, sib.Status, page.Page)
				continue
			}
			vidTask := Task{Site: "bilibili", Kind: "video", TargetID: v.BVID, CID: page.CID, Page: page.Page, Source: t.Source, LinkedVideo: true, ProgressOwner: t, ProgressPrefix: "videos/" + v.BVID + "/", Attempts: t.Attempts}
			switch {
			case detail.Author.Mid == dyn.Author.Mid:
			case forward:
				if dir, dirErr := library.EnsureWithinRoot(cacheRoot, filepath.Join(authorDir, "forwards", detail.BVID)); dirErr == nil {
					vidTask.ItemDir, vidTask.ViaName, vidTask.ViaDynamicID = dir, dyn.Author.Name, dyn.ID
				}
			case detail.HasStaffMember(dyn.Author.Mid):
				// A collaboration video posted by a member who is not the uploader.
				if dir, dirErr := library.EnsureWithinRoot(cacheRoot, filepath.Join(authorDir, "videos", detail.BVID)); dirErr == nil {
					vidTask.ItemDir = dir
				}
			}
			if err := m.executeVideoTaskWithDetail(ctx, &vidTask, &detail); err != nil {
				t.Attempts = vidTask.Attempts
				if isSiblingTaskFileOwnedError(err) {
					m.logf("INFO", "download linked video deferred: site=bilibili task=%s page=P%02d",
						taskLogID(t), page.Page)
					continue
				}
				if isStopError(err) || isStorageError(err) || ctx.Err() != nil {
					return err
				}
				partialErrors = append(partialErrors, fmt.Sprintf("video %s P%d: %v", v.BVID, page.Page, err))
			} else {
				t.Attempts = vidTask.Attempts
			}
			if vidTask.Status == "partial" {
				partialErrors = append(partialErrors, fmt.Sprintf("video %s P%d: 部分缓存", v.BVID, page.Page))
			}
		}
	}

	status := "complete"
	var missing []library.MissingRecord
	if dyn.Degraded {
		status = "partial"
		t.Status = "partial"
		missing = append(missing, library.MissingRecord{Item: "dynamic", Reason: fmt.Sprintf("类型不支持 (%s)", dyn.TypeLabel)})
		t.ErrorMessage = summarizeMissingReasons(missing)
	}
	if len(partialErrors) > 0 {
		status = "partial"
		t.Status = "partial"
		for _, pe := range partialErrors {
			missing = append(missing, library.MissingRecord{Item: "media", Reason: pe})
		}
	}

	mediaFiles, _ = preserveValidPreviousImages(itemDir, previous, exists, mediaFiles, nil)

	meta := library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:" + dyn.ID,
		Site:        "bilibili",
		Kind:        "dynamic",
		Status:      status,
		Title:       dyn.Title,
		Text:        dyn.Text,
		DynamicType: dyn.Type,
		TypeLabel:   dyn.TypeLabel,
		URL:         dyn.CanonicalURL,
		PubTs:       dyn.PubTs,
		CachedAt:    previous.CachedAt,
		Author: library.ItemAuthor{
			Mid:  dyn.Author.Mid,
			Name: dyn.Author.Name,
			Face: dyn.Author.Face,
		},
		Media:   mediaFiles,
		Videos:  videoRefs,
		Links:   buildSiteItemLinks(dyn.Links, previous.Links),
		Card:    buildSiteItemRichCard(dyn.Card, previous.Card),
		Missing: missing,
	}
	stampCacheStandardAndAssets(&meta, 0, 0, dynAssets)
	preserveUserRecheckDecisions(&meta, previous, exists, "")

	savedMeta, saveErr := m.lib.SaveItem(itemDir, meta)
	if saveErr != nil {
		return saveErr
	}
	t.ItemKey = savedMeta.ItemKey
	finalSaved = true

	if len(partialErrors) > 0 {
		return partialDynamicError(partialErrors, imageFailure)
	}
	return nil
}

// Keep the image error classification when aggregating multiple missing files.
func partialDynamicError(messages []string, imageFailure error) error {
	message := fmt.Sprintf("部分媒体下载失败 (%s)", strings.Join(messages, "; "))
	if imageFailure == nil {
		return errors.New(message)
	}
	return &site.Error{Site: site.Bilibili, Kind: classifyDownloadError(imageFailure), Message: message}
}

// motionRelName is where the motion clip of a dynamic's idx-th live photo
// (实况) is kept, next to its still.
func motionRelName(idx int, rawURL string) string {
	ext := ".mp4"
	if u, err := url.Parse(rawURL); err == nil {
		switch e := strings.ToLower(path.Ext(u.Path)); e {
		case ".mp4", ".mov", ".m4v":
			ext = e
		}
	}
	return fmt.Sprintf("images/%02d_live%s", idx+1, ext)
}

// cacheLiveMotion keeps the motion clip of a live photo with its still. Clips
// that require MP4 validation/moov relocation are downloaded to a *.stage.part
// staging path and atomically renamed to their final name only after validation
// passes (remote.md §6.1).
func (m *Manager) cacheLiveMotion(ctx context.Context, t *Task, itemDir string, previous library.ItemMetadata, exists bool, idx int, liveURL string, partialErrors *[]string) (*library.MediaFile, error) {
	if liveURL == "" {
		return nil, nil
	}
	relName := motionRelName(idx, liveURL)
	if exists {
		for _, media := range previous.Media {
			if media.Role == "motion" && media.Source == liveURL {
				relName = media.Path
				break
			}
		}
	}
	if mediaIsValid(previous, relName) {
		for _, media := range previous.Media {
			if media.Path == relName {
				m.setFileProgress(t, "motion", relName, "completed", media.Bytes, media.Bytes, 0)
				file := media
				return &file, nil
			}
		}
	}
	fullPath, err := library.ResolveItemPath(itemDir, relName)
	if err != nil {
		return nil, err
	}
	if err := m.claimTaskFile(t, itemDir, relName, fullPath); err != nil {
		return nil, err
	}

	needsMP4Check := strings.EqualFold(path.Ext(relName), ".mp4") || strings.EqualFold(path.Ext(relName), ".m4v") || strings.EqualFold(path.Ext(relName), ".mov")
	if !needsMP4Check {
		m.setFileProgress(t, "motion", relName, "downloading", 0, 0, 0)
		n, sha, dlErr := m.downloadFileWithRange(ctx, []string{liveURL}, fullPath, t)
		if dlErr != nil {
			m.setFileProgress(t, "motion", relName, "failed", 0, 0, 0)
			if isStopError(dlErr) || isStorageError(dlErr) || ctx.Err() != nil {
				return nil, dlErr
			}
			*partialErrors = append(*partialErrors, fmt.Sprintf("img_%02d 实况: %v", idx+1, dlErr))
			return nil, nil
		}
		m.setFileProgress(t, "motion", relName, "completed", n, n, 0)
		return &library.MediaFile{Role: "motion", Path: relName, Bytes: n, SHA256: sha, Source: liveURL}, nil
	}

	stageRel := relName + stageSuffix
	stagePath := fullPath + stageSuffix
	m.setFileProgress(t, "motion", relName, "downloading", 0, 0, 0)
	_, _, err = m.downloadFileWithRange(ctx, []string{liveURL}, stagePath, t)
	if err != nil {
		if ctx.Err() == nil && !fileOrPartExists(stagePath) {
			m.removeTempTaskProgress(t, stageRel)
		}
		m.setFileProgress(t, "motion", relName, "failed", 0, 0, 0)
		if isStopError(err) || isStorageError(err) || ctx.Err() != nil {
			return nil, err
		}
		*partialErrors = append(*partialErrors, fmt.Sprintf("img_%02d 实况: %v", idx+1, err))
		return nil, nil
	}

	// Keep the clip a plain progressive MP4 with moov ahead of mdat (losslessly
	// repackaging QuickTime .mov LivePhotos into standard ISO BMFF MP4 too).
	m.setFileProgress(t, "motion", relName, "verifying", 0, 0, 0)
	summary, repackaged, vErr := EnsureLivePhotoMP4Context(ctx, stagePath, 0)
	if vErr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		_ = os.Remove(stagePath)
		m.removeTempTaskProgress(t, stageRel)
		m.setFileProgress(t, "motion", relName, "failed", 0, 0, 0)
		*partialErrors = append(*partialErrors, fmt.Sprintf("img_%02d 实况: %v", idx+1, vErr))
		return nil, nil
	}
	if repackaged && strings.EqualFold(path.Ext(relName), ".mov") {
		mp4Rel := strings.TrimSuffix(relName, path.Ext(relName)) + ".mp4"
		if mp4Full, pErr := library.ResolveItemPath(itemDir, mp4Rel); pErr == nil {
			if cErr := m.claimTaskFile(t, itemDir, mp4Rel, mp4Full); cErr == nil {
				relName = mp4Rel
				fullPath = mp4Full
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.Rename(stagePath, fullPath); err != nil {
		return nil, err
	}
	m.removeTempTaskProgress(t, stageRel)
	m.setFileProgress(t, "motion", relName, "completed", summary.FileBytes, summary.FileBytes, 0)
	return &library.MediaFile{
		Role:     "motion",
		Path:     relName,
		Bytes:    summary.FileBytes,
		SHA256:   summary.SHA256,
		Source:   liveURL,
		Width:    summary.Width,
		Height:   summary.Height,
		Duration: int(math.Round(summary.DurationSec)),
	}, nil
}

func guessImageExt(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err == nil && u.Path != "" {
		cleanPath := u.Path
		if at := strings.IndexByte(cleanPath, '@'); at >= 0 {
			cleanPath = cleanPath[:at]
		}
		ext := strings.ToLower(path.Ext(cleanPath))
		switch ext {
		case ".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif", ".heic":
			return ext
		}
	}
	return ".jpg"
}

func dedupeDynamicImages(in []site.DynamicMedia) []site.DynamicMedia {
	indexByKey := make(map[string]int, len(in))
	out := make([]site.DynamicMedia, 0, len(in))
	for _, img := range in {
		img.URL = site.NormalizeBilibiliImageURL(img.URL)
		key := BilibiliDynamicImageKey(img.URL)
		if key == "" {
			key = strings.TrimSpace(img.URL)
		}
		if key != "" {
			if prevIdx, exists := indexByKey[key]; exists {
				if out[prevIdx].LiveURL == "" && img.LiveURL != "" {
					out[prevIdx].LiveURL = img.LiveURL
				}
				if out[prevIdx].Width == 0 && img.Width > 0 {
					out[prevIdx].Width = img.Width
				}
				if out[prevIdx].Height == 0 && img.Height > 0 {
					out[prevIdx].Height = img.Height
				}
				if out[prevIdx].SizeKB == 0 && img.SizeKB > 0 {
					out[prevIdx].SizeKB = img.SizeKB
				}
				continue
			}
			indexByKey[key] = len(out)
		}
		out = append(out, img)
	}
	return out
}

func dedupeDynamicVideos(in []site.DynamicVideoRef) []site.DynamicVideoRef {
	seen := make(map[string]bool, len(in))
	out := in[:0:0]
	for _, v := range in {
		if v.BVID != "" && seen[v.BVID] {
			continue
		}
		seen[v.BVID] = true
		out = append(out, v)
	}
	return out
}

func (m *Manager) executeBilibiliDynamicStaged(
	ctx context.Context,
	t *Task,
	dyn site.DynamicItem,
	previous library.ItemMetadata,
	itemDir, authorDir, cacheRoot string,
	forward bool,
	videoRefs []string,
	dynAssets []string,
	mode string,
	isConflict bool,
) (result error) {
	stageCapture := conflictStageCaptureFromContext(ctx)
	var stageDir string
	if stageCapture != nil {
		stageDir = stageCapture.stageDir
		isConflict = true
		if mode == "" {
			mode = ConflictResolveKeepBoth
		}
	} else {
		stageDir = filepath.Join(itemDir, library.SwapStageDirPrefix+newSwapToken())
		if err := os.MkdirAll(stageDir, 0o700); err != nil {
			return err
		}
		untrackStage := m.trackActiveStageDir(stageDir)
		defer func() {
			untrackStage()
			_ = library.RemoveTempSubdirSafe(itemDir, stageDir)
		}()
	}

	forceOverwrite := effectiveForceOverwrite(ctx, t.Source, t.ForceOverwrite)
	if stageCapture != nil {
		forceOverwrite = false
	}
	var mediaFiles []library.MediaFile
	var partialErrors []string
	var imageFailure error

	// Monotonic orig.json protection (Invariant #4): never lose valid local orig.json!
	if dyn.Origin != nil {
		origBytes, err := json.MarshalIndent(dyn.Origin, "", "  ")
		if err != nil {
			return err
		}
		n, sha, err := writeBytesToStage(stageDir, "orig.json", origBytes)
		if err != nil {
			return err
		}
		mediaFiles = append(mediaFiles, library.MediaFile{Role: "snapshot", Path: "orig.json", Bytes: n, SHA256: sha})
	} else if !isConflict && !forceOverwrite && mediaIsValid(previous, "orig.json") {
		if mf, err := copyLocalMediaToStageAs(previous, "orig.json", "orig.json", "snapshot", stageDir); err == nil {
			mediaFiles = append(mediaFiles, *mf)
		}
	}

	var prevLocalImages []library.MediaFile
	localBySource := make(map[string]library.MediaFile, len(previous.Media))
	localModifiedBySource := make(map[string]library.MediaFile)
	if !forceOverwrite {
		for _, mf := range previous.Media {
			if mf.Role == "image" && mediaIsValid(previous, mf.Path) {
				prevLocalImages = append(prevLocalImages, mf)
				if mf.Source != "" {
					localBySource[BilibiliDynamicImageKey(mf.Source)] = mf
				}
			} else if mf.Role == "image" && mediaFileIsValidOrModified(previous, mf) {
				if mf.Source != "" {
					localModifiedBySource[BilibiliDynamicImageKey(mf.Source)] = mf
				}
			}
		}
	}
	prevLocalVideos, _ := library.DedupeVideoRefs(previous.Videos)
	var pureDelLocalImgIdxs []int
	isPureMediaDeletion := false
	matchedLocalImgSet := make(map[int]bool)
	if !isConflict && !forceOverwrite && mode == "" {
		if idxs, ok := matchBilibiliDynamicPureDeletion(prevLocalImages, prevLocalVideos, dyn.Images, videoRefs); ok {
			pureDelLocalImgIdxs = idxs
			isPureMediaDeletion = true
			for _, li := range idxs {
				matchedLocalImgSet[li] = true
			}
		}
	}

	stageSub := cloneStageSubtask(t, stageDir)
	if stageCapture == nil {
		defer func() {
			syncStageSubtaskToOwner(t, &stageSub, result)
		}()
	}

	for idx, img := range dyn.Images {
		imgURL := site.NormalizeBilibiliImageURL(img.URL)
		ext := guessImageExt(imgURL)
		isGIFSlot := strings.EqualFold(ext, ".gif")
		slotIdx := idx
		if isPureMediaDeletion && idx < len(pureDelLocalImgIdxs) {
			slotIdx = parseDynamicImageSlotIndex(prevLocalImages[pureDelLocalImgIdxs[idx]].Path, idx)
		}
		relStem := fmt.Sprintf("images/%02d", slotIdx+1)
		relName := relStem + ext
		cleanSrc := BilibiliDynamicImageKey(imgURL)
		localImg, hasSameSource := localBySource[cleanSrc]

		var still library.MediaFile
		reusedStill := false
		var upgradeTarget *bilibiliImageUpgradeTarget
		reuseRel := relName
		if hasSameSource {
			if localExt := strings.ToLower(path.Ext(localImg.Path)); localExt != "" {
				reuseRel = relStem + localExt
			}
		}
		localImgSuspectedPH := false
		if hasSameSource {
			if localFull, rErr := library.ResolveItemPath(previous.ItemDir, localImg.Path); rErr == nil {
				slotIsGIF := isGIFSlot || localImg.GIF || site.URLExplicitlyNamesGIFImage(localImg.Source)
				localImgSuspectedPH = site.LooksLikeExpiredPlaceholderImageFileForSite(site.Bilibili, localFull, firstNonEmptyStr(imgURL, localImg.Source), img.Width, img.Height, slotIsGIF)
			}
		}
		if !forceOverwrite && hasSameSource && !localImgSuspectedPH {
			shouldUpgrade := false
			if localFull, rErr := library.ResolveItemPath(previous.ItemDir, localImg.Path); rErr == nil {
				shouldUpgrade = ShouldUpgradeLocalImageSlot(
					localFull,
					localImg.Path,
					localImg.Source,
					localImg.Width,
					localImg.Height,
					[]string{imgURL},
					img.Width,
					img.Height,
					ImageSlotUpgradeOptions{
						LocalCacheStandardVersion:  previous.CacheStandardVersion,
						TargetCacheStandardVersion: library.BilibiliDynamicStandardVersion,
						UpgradeCandidate: func(localPath, localSource string) bool {
							return BilibiliImageSlotNeedsUpgrade(previous.ItemDir, localPath, localSource)
						},
					},
				)
				if shouldUpgrade {
					upgradeTarget = &bilibiliImageUpgradeTarget{
						localFull: localFull,
						localW:    localImg.Width,
						localH:    localImg.Height,
					}
				}
			}
			if !shouldUpgrade {
				if copied, cErr := copyLocalMediaToStageAs(previous, localImg.Path, reuseRel, "image", stageDir); cErr == nil {
					still = *copied
					reusedStill = true
				}
			}
		}
		if !reusedStill {
			savedStill, dlErr := m.downloadBilibiliImageStagedWithUpgrade(ctx, &stageSub, stageDir, previous, false, "image", relName, imgURL, img.Width, img.Height, isGIFSlot, upgradeTarget)
			if dlErr != nil {
				if isStopError(dlErr) || isStorageError(dlErr) || ctx.Err() != nil {
					return dlErr
				}
				// Invariant #3 & lossless upgrade safety: reuse verified non-placeholder local image on
				// mixed V2 edits when CDN expired or when an upgrade candidate fails/downgrades!
				if hasSameSource && !localImgSuspectedPH && !forceOverwrite {
					if copied, cErr := copyLocalMediaToStageAllowModified(previous, localImg.Path, reuseRel, "image", stageDir); cErr == nil {
						still = *copied
						reusedStill = true
					}
				} else if !hasSameSource && !isConflict && !forceOverwrite {
					if modImg, hasMod := localModifiedBySource[cleanSrc]; hasMod {
						modReuseRel := relName
						if localExt := strings.ToLower(path.Ext(modImg.Path)); localExt != "" {
							modReuseRel = relStem + localExt
						}
						if copied, cErr := copyLocalMediaToStageAllowModified(previous, modImg.Path, modReuseRel, "image", stageDir); cErr == nil {
							still = *copied
							reusedStill = true
						}
					}
				}
				if !reusedStill {
					if stageCapture != nil {
						stageCapture.degraded = true
						if stageCapture.degradedMsg == "" {
							stageCapture.degradedMsg = sanitizeConflictText(dlErr.Error(), 200)
						}
					} else if isDegradedSiteError(dlErr) && (isConflict || forceOverwrite) {
						return wrapRemoteDegraded(dlErr)
					}
					if imageFailure == nil {
						imageFailure = dlErr
					}
					partialErrors = append(partialErrors, fmt.Sprintf("img_%02d: %v", idx+1, dlErr))
					continue
				}
			} else {
				still = *savedStill
			}
		}
		m.setFileProgress(t, "image", still.Path, "completed", still.Bytes, still.Bytes, 0)

		// LivePhoto motion clip
		if img.LiveURL != "" {
			mRel := motionRelName(slotIdx, img.LiveURL)
			var motionMF *library.MediaFile
			if !forceOverwrite && hasSameSource && localImg.Motion != "" && mediaIsValid(previous, localImg.Motion) {
				keepMotionRel := mRel
				if localMExt := strings.ToLower(path.Ext(localImg.Motion)); localMExt != "" {
					keepMotionRel = fmt.Sprintf("images/%02d_live%s", slotIdx+1, localMExt)
				}
				if copiedM, mErr := copyLocalMediaToStageAs(previous, localImg.Motion, keepMotionRel, "motion", stageDir); mErr == nil {
					motionMF = copiedM
				}
			}
			if motionMF == nil {
				stagedMotion, mErr := stagedFullPath(stageDir, mRel)
				if mErr != nil {
					return mErr
				}
				rawStage := stagedMotion + stageSuffix
				_, _, dlErr := m.downloadFileWithRange(ctx, []string{img.LiveURL}, rawStage, &stageSub)
				if dlErr == nil {
					if summary, repackaged, vErr := EnsureLivePhotoMP4Context(ctx, rawStage, 0); vErr == nil {
						if repackaged && strings.EqualFold(path.Ext(mRel), ".mov") {
							mRel = strings.TrimSuffix(mRel, path.Ext(mRel)) + ".mp4"
							if updatedPath, pErr := stagedFullPath(stageDir, mRel); pErr == nil {
								stagedMotion = updatedPath
							}
						}
						if rErr := os.Rename(rawStage, stagedMotion); rErr == nil {
							motionMF = &library.MediaFile{
								Role:     "motion",
								Path:     mRel,
								Bytes:    summary.FileBytes,
								SHA256:   summary.SHA256,
								Source:   img.LiveURL,
								Width:    summary.Width,
								Height:   summary.Height,
								Duration: int(math.Round(summary.DurationSec)),
							}
						}
					} else {
						_ = os.Remove(rawStage)
					}
				} else if isStopError(dlErr) || isStorageError(dlErr) || ctx.Err() != nil {
					return dlErr
				}
			}
			if motionMF != nil {
				still.Motion = motionMF.Path
				mediaFiles = append(mediaFiles, *motionMF)
			} else {
				partialErrors = append(partialErrors, fmt.Sprintf("img_%02d 实况下载失败", slotIdx+1))
			}
		} else if !isConflict && hasSameSource && localImg.Motion != "" && mediaIsValid(previous, localImg.Motion) {
			mRel := fmt.Sprintf("images/%02d_live%s", slotIdx+1, filepath.Ext(localImg.Motion))
			if copiedM, mErr := copyLocalMediaToStageAs(previous, localImg.Motion, mRel, "motion", stageDir); mErr == nil {
				still.Motion = copiedM.Path
				mediaFiles = append(mediaFiles, *copiedM)
			}
		}
		mediaFiles = append(mediaFiles, still)
	}

	// DEC-102: Preserve author-removed local dynamic images (+ motion clips) and linked video refs.
	finalVideoRefs := videoRefs
	if isPureMediaDeletion {
		existingPaths := make(map[string]bool, len(mediaFiles))
		for _, mf := range mediaFiles {
			existingPaths[mf.Path] = true
		}
		for j, li := range prevLocalImages {
			if matchedLocalImgSet[j] || existingPaths[li.Path] {
				continue
			}
			copiedImg, cErr := copyLocalMediaToStageAs(previous, li.Path, li.Path, "image", stageDir)
			if cErr != nil || copiedImg == nil {
				continue
			}
			keptImg := *copiedImg
			keptImg.Source = firstNonEmptyStr(li.Source, keptImg.Source)
			keptImg.GIF = li.GIF
			if li.Motion != "" && mediaIsValid(previous, li.Motion) && !existingPaths[li.Motion] {
				if copiedM, mErr := copyLocalMediaToStageAs(previous, li.Motion, li.Motion, "motion", stageDir); mErr == nil && copiedM != nil {
					keptImg.Motion = copiedM.Path
					mediaFiles = append(mediaFiles, *copiedM)
					existingPaths[copiedM.Path] = true
				}
			}
			mediaFiles = append(mediaFiles, keptImg)
			existingPaths[keptImg.Path] = true
		}
		// Keep Role=="image" entries stably ordered by slot index (01, 02, 03...)
		// so meta.Media, gallery display, and future ordered subsequence checks stay aligned.
		var imgPositions []int
		var imgEntries []library.MediaFile
		for idx, mf := range mediaFiles {
			if mf.Role == "image" {
				imgPositions = append(imgPositions, idx)
				imgEntries = append(imgEntries, mf)
			}
		}
		if len(imgEntries) > 1 {
			sort.SliceStable(imgEntries, func(a, b int) bool {
				return parseDynamicImageSlotIndex(imgEntries[a].Path, a) < parseDynamicImageSlotIndex(imgEntries[b].Path, b)
			})
			for k, pos := range imgPositions {
				mediaFiles[pos] = imgEntries[k]
			}
		}
		if len(prevLocalVideos) > len(videoRefs) {
			seenRef := make(map[string]bool, len(prevLocalVideos))
			merged := make([]string, 0, len(prevLocalVideos))
			for _, ref := range prevLocalVideos {
				if !seenRef[ref] {
					seenRef[ref] = true
					merged = append(merged, ref)
				}
			}
			for _, ref := range videoRefs {
				if !seenRef[ref] {
					seenRef[ref] = true
					merged = append(merged, ref)
				}
			}
			finalVideoRefs = merged
		}
	}

	preserveCompleteDynamic := !isConflict && !forceOverwrite && previous.Status == "complete"
	for _, v := range dyn.Videos {
		if v.BVID == "" || !t.CacheLinkedVideos || m.skipTextMedia(library.CanonicalItemKey("bilibili", "video", v.BVID)) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if stageCapture != nil {
			lv, lvErr := m.stageLinkedBilibiliVideoForConflict(ctx, t, dyn, v.BVID, stageDir, forward)
			if lvErr != nil {
				if isStopError(lvErr) || isStorageError(lvErr) || ctx.Err() != nil {
					return lvErr
				}
				stageCapture.degraded = true
				if stageCapture.degradedMsg == "" {
					stageCapture.degradedMsg = sanitizeConflictText(lvErr.Error(), 200)
				}
				partialErrors = append(partialErrors, fmt.Sprintf("video %s: %v", v.BVID, lvErr))
				continue
			}
			stageCapture.linkedVideos = append(stageCapture.linkedVideos, lv)
			if lv.Status != ConflictStageStatusReady {
				stageCapture.degraded = true
				partialErrors = append(partialErrors, fmt.Sprintf("video %s: 部分媒体缺失", v.BVID))
			}
			continue
		}
		if m.client == nil {
			return m.requireBiliAuth("download:video")
		}
		detail, err := m.client.VideoDetail(ctx, v.BVID)
		if err != nil {
			if preserveCompleteDynamic && isDegradedSiteError(err) {
				// Never abort or degrade an already-complete dynamic because a linked
				// video was later deleted, locked, or blocked on the remote site (DEC-096).
				continue
			}
			return err
		}
		if detail.IsUpowerLocked() {
			if preserveCompleteDynamic {
				continue
			}
			partialErrors = append(partialErrors, fmt.Sprintf("video %s: %s", v.BVID, site.UpowerLockedMessage))
			continue
		}
		for _, page := range detail.Pages {
			if err := ctx.Err(); err != nil {
				return err
			}
			if sib, hasSib, sibErr := m.findSiblingNonTerminalVideoTask(t.TaskID, v.BVID, page.CID); sibErr != nil {
				return sibErr
			} else if hasSib {
				m.logf("INFO", "download linked video skipped: site=bilibili task=%s sibling=%s status=%s page=P%02d",
					taskLogID(t), sib.TaskID, sib.Status, page.Page)
				continue
			}
			vidTask := Task{
				Site:               "bilibili",
				Kind:               "video",
				TargetID:           v.BVID,
				CID:                page.CID,
				Page:               page.Page,
				Source:             t.Source,
				ConflictResolution: mode,
				ForceOverwrite:     forceOverwrite,
				LinkedVideo:        true,
				ProgressOwner:      t,
				ProgressPrefix:     "videos/" + v.BVID + "/",
				Attempts:           t.Attempts,
			}
			switch {
			case detail.Author.Mid == dyn.Author.Mid:
			case forward:
				if dir, dirErr := library.EnsureWithinRoot(cacheRoot, filepath.Join(authorDir, "forwards", detail.BVID)); dirErr == nil {
					vidTask.ItemDir, vidTask.ViaName, vidTask.ViaDynamicID = dir, dyn.Author.Name, dyn.ID
				}
			case detail.HasStaffMember(dyn.Author.Mid):
				if dir, dirErr := library.EnsureWithinRoot(cacheRoot, filepath.Join(authorDir, "videos", detail.BVID)); dirErr == nil {
					vidTask.ItemDir = dir
				}
			}
			if err := m.executeVideoTaskWithDetail(ctx, &vidTask, &detail); err != nil {
				t.Attempts = vidTask.Attempts
				if isSiblingTaskFileOwnedError(err) {
					m.logf("INFO", "download linked video deferred: site=bilibili task=%s page=P%02d",
						taskLogID(t), page.Page)
					continue
				}
				if errors.Is(err, ErrConflictDetected) || errors.Is(err, ErrRemoteDegradedRefused) || isStopError(err) || isStorageError(err) || ctx.Err() != nil {
					return err
				}
				if preserveCompleteDynamic && isDegradedSiteError(err) {
					continue
				}
				partialErrors = append(partialErrors, fmt.Sprintf("video %s P%d: %v", v.BVID, page.Page, err))
			} else {
				t.Attempts = vidTask.Attempts
			}
		}
	}

	if stageCapture != nil {
		if len(partialErrors) > 0 {
			stageCapture.degraded = true
			if stageCapture.degradedMsg == "" {
				stageCapture.degradedMsg = sanitizeConflictText(strings.Join(partialErrors, "; "), 200)
			}
		}
	} else if len(partialErrors) > 0 && (isConflict || forceOverwrite) {
		return wrapRemoteDegradedMsg(fmt.Sprintf("新版部分媒体已失效，已保留本地原文件 (%s)", strings.Join(partialErrors, "; ")))
	}

	status := "complete"
	var missing []library.MissingRecord
	if len(partialErrors) > 0 {
		status = "partial"
		t.Status = "partial"
		for _, pe := range partialErrors {
			missing = append(missing, library.MissingRecord{Item: "media", Reason: pe})
		}
	}
	mediaFiles, _ = preserveValidPreviousImagesForStage(itemDir, stageDir, previous, !isConflict && !forceOverwrite && mode == "", mediaFiles, nil)
	v2Text := dyn.Text
	var prevLinks []library.ItemLink
	var prevCard *library.ItemRichCard
	if !isConflict && !forceOverwrite {
		v2Text = preserveMonotonicText(previous.Text, dyn.Text, false)
		prevLinks = previous.Links
		prevCard = previous.Card
	}
	v2Meta := library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:" + dyn.ID,
		Site:        "bilibili",
		Kind:        "dynamic",
		Status:      status,
		Title:       dyn.Title,
		Text:        v2Text,
		DynamicType: dyn.Type,
		TypeLabel:   dyn.TypeLabel,
		URL:         dyn.CanonicalURL,
		PubTs:       dyn.PubTs,
		CachedAt:    previous.CachedAt,
		Author:      library.ItemAuthor{Mid: dyn.Author.Mid, Name: dyn.Author.Name, Face: dyn.Author.Face},
		Media:       mediaFiles,
		Videos:      finalVideoRefs,
		Links:       buildSiteItemLinks(dyn.Links, prevLinks),
		Card:        buildSiteItemRichCard(dyn.Card, prevCard),
		Missing:     missing,
		Via:         previous.Via,
	}
	finalAssets := dynAssets
	if isPureMediaDeletion {
		var mergedAssets []string
		seenAsset := make(map[string]bool)
		for _, ref := range finalVideoRefs {
			if tok := library.SanitizeMediaToken(strings.TrimPrefix(ref, "video:")); tok != "" && !seenAsset[tok] {
				seenAsset[tok] = true
				mergedAssets = append(mergedAssets, tok)
			}
		}
		for _, mf := range mediaFiles {
			if mf.Role == "image" {
				if tok := cleanBilibiliImageIdentity(mf.Source); tok != "" && !seenAsset[tok] {
					seenAsset[tok] = true
					mergedAssets = append(mergedAssets, tok)
				}
			}
		}
		if len(mergedAssets) > 0 {
			finalAssets = mergedAssets
		}
	}
	stampCacheStandardAndAssets(&v2Meta, 0, 0, finalAssets)

	if stageCapture != nil {
		hasReadyLinked := false
		for _, lv := range stageCapture.linkedVideos {
			if lv.AlreadyIn || lv.Status == ConflictStageStatusReady || len(lv.Meta.Parts) > 0 {
				hasReadyLinked = true
				break
			}
		}
		if localHasValidMedia(previous) && !stagedMetaHasPrimaryMedia(v2Meta, stageDir) && !hasReadyLinked {
			return wrapRemoteDegradedMsg("源站未返回可用媒体文件，已保留本地原文件")
		}
		stageCapture.meta = v2Meta
		stageCapture.hasMeta = true
		return nil
	}

	saved, err := m.commitStagedItemSwap(itemDir, previous, true, v2Meta, stageDir, mode, forceOverwrite)
	if err != nil {
		return err
	}
	t.ItemKey = saved.ItemKey
	if len(partialErrors) > 0 {
		return partialDynamicError(partialErrors, imageFailure)
	}
	return nil
}
