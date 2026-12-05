package download

import (
	"context"
	"os"
	"strings"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func (m *Manager) saveVideoCover(ctx context.Context, task *Task, meta *library.ItemMetadata, coverURL string, cfg settings.DownloadSettings) error {
	coverURL = bilibili.NormalizeImageURL(coverURL)
	if !cfg.SaveCover || coverURL == "" {
		clearMissing(meta, "cover")
		return nil
	}
	guessedExt := guessImageExt(coverURL)
	rel := "cover" + guessedExt
	var existingCover *library.MediaFile
	for i := range meta.Media {
		if meta.Media[i].Role != "cover" {
			continue
		}
		cp := meta.Media[i]
		existingCover = &cp
		rel = cp.Path
		break
	}
	isGIFSlot := strings.EqualFold(guessedExt, ".gif")
	var upgradeTarget *bilibiliImageUpgradeTarget
	if existingCover != nil && mediaIsValid(*meta, existingCover.Path) {
		if oldFull, rErr := library.ResolveItemPath(meta.ItemDir, existingCover.Path); rErr == nil {
			slotIsGIF := isGIFSlot || existingCover.GIF || site.URLExplicitlyNamesGIFImage(existingCover.Source)
			isSuspectedPH := site.LooksLikeExpiredPlaceholderImageFileForSite(site.Bilibili, oldFull, firstNonEmptyStr(coverURL, existingCover.Source), 0, 0, slotIsGIF)
			shouldUpgrade := !isSuspectedPH && ShouldUpgradeLocalImageSlot(
				oldFull,
				existingCover.Path,
				existingCover.Source,
				existingCover.Width,
				existingCover.Height,
				[]string{coverURL},
				0,
				0,
				ImageSlotUpgradeOptions{
					LocalCacheStandardVersion:  meta.CacheStandardVersion,
					TargetCacheStandardVersion: library.BilibiliVideoStandardVersion,
					UpgradeCandidate: func(localPath, localSource string) bool {
						return BilibiliImageSlotNeedsUpgrade(meta.ItemDir, localPath, localSource)
					},
				},
			)
			if shouldUpgrade {
				upgradeTarget = &bilibiliImageUpgradeTarget{
					localFull: oldFull,
					localW:    existingCover.Width,
					localH:    existingCover.Height,
				}
			}
		}
	}
	saved, err := m.downloadBilibiliImageStagedWithUpgrade(ctx, task, meta.ItemDir, *meta, true, "cover", rel, coverURL, 0, 0, isGIFSlot, upgradeTarget)
	if err != nil {
		if upgradeTarget != nil && !isStopError(err) && !isStorageError(err) && ctx.Err() == nil {
			// Retain verified existing cover on upgrade failure or downgrade rejection.
			clearMissing(meta, "cover")
			return nil
		}
		addMissing(meta, "cover", "封面保存失败 ("+bilibili.KindOf(err)+")")
		if isStopError(err) || isStorageError(err) || ctx.Err() != nil {
			return err
		}
		return nil
	}
	kept := make([]library.MediaFile, 0, len(meta.Media))
	for _, file := range meta.Media {
		if file.Role == "cover" && file.Path != saved.Path {
			if oldFull, rErr := library.ResolveItemPath(meta.ItemDir, file.Path); rErr == nil {
				oldSHA, oldBytes, hErr := hashFileSHA256(oldFull)
				v1Reg := library.ManifestFile{Path: file.Path, Role: "cover", Bytes: file.Bytes, SHA256: file.SHA256}
				if (task == nil || !task.ForceOverwrite) && hErr == nil && !strings.EqualFold(oldSHA, saved.SHA256) && isPrevFileLocallyModifiedValid(*meta, file, v1Reg, oldFull, oldBytes, oldSHA) {
					if !m.quarantineSwapLeftovers(meta.ItemDir, *meta, []swapQuarantinePending{{
						rel:      file.Path,
						prevFull: oldFull,
						source:   QuarantineNoticeSourceLocallyModified,
						reason:   "本地已改动的旧封面在被新版替换前已移入条目隔离目录（未删除）",
					}}) {
						// Quarantine failed: keep old cover on disk rather than deleting it.
						kept = append(kept, file)
						continue
					}
				} else {
					_ = os.Remove(oldFull)
				}
			}
			continue
		}
		kept = append(kept, file)
	}
	meta.Media = mergeMediaFiles(kept, []library.MediaFile{*saved})
	clearMissing(meta, "cover")
	return m.saveVideoManifest(task, meta, false)
}

// mediaAlreadyCompleted reports whether a registered manifest file is valid on
// disk, or was already completed and later moved away in remote/export mode.
func (m *Manager) mediaAlreadyCompleted(meta library.ItemMetadata, file library.MediaFile) bool {
	if file.Path == "" {
		return false
	}
	if library.VerifyMediaFile(meta.ItemDir, file, true) {
		return true
	}
	if m.lib != nil && m.lib.AllowMovedFiles() && file.Bytes > 0 && file.SHA256 != "" {
		if full, err := library.ResolveItemPath(meta.ItemDir, file.Path); err == nil {
			if _, statErr := os.Stat(full); os.IsNotExist(statErr) {
				return true
			}
		}
	}
	return false
}
