package download

import (
	"context"
	"os"
	"strings"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func (m *Manager) saveVideoCover(ctx context.Context, task *Task, meta *library.ItemMetadata, coverURL string, cfg settings.DownloadSettings) error {
	if !cfg.SaveCover || coverURL == "" {
		clearMissing(meta, "cover")
		return nil
	}
	guessedExt := guessImageExt(coverURL)
	rel := "cover" + guessedExt
	for _, file := range meta.Media {
		if file.Role != "cover" {
			continue
		}
		rel = file.Path
		break
	}
	isGIFSlot := strings.EqualFold(guessedExt, ".gif")
	saved, err := m.downloadBilibiliImageStaged(ctx, task, meta.ItemDir, *meta, true, "cover", rel, coverURL, 0, 0, isGIFSlot)
	if err != nil {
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
				_ = os.Remove(oldFull)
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
