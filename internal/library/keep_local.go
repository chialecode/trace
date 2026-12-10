package library

import (
	"path/filepath"
	"strings"

	"github.com/chialecode/trace/internal/storage"
)

// ItemTargetsVideo reports whether meta (in the context of optional taskKind)
// represents a video item whose playability requires at least one verified
// video file on disk (e.g., Bilibili video, Douyin video, Weibo 1034 video),
// as opposed to a dynamic/post/note or live recording.
func ItemTargetsVideo(meta ItemMetadata, taskKind string) bool {
	itemKind := strings.ToLower(strings.TrimSpace(meta.Kind))
	if itemKind == "video" || len(meta.ExpectedPages) > 0 {
		return true
	}
	if itemKind == "dynamic" || itemKind == "live" {
		return false
	}
	normTaskKind := strings.ToLower(strings.TrimSpace(taskKind))
	switch normTaskKind {
	case "video", "upgrade", "supplement":
		return true
	default:
		return false
	}
}

func nonTempRelPath(rel string) string {
	rel = strings.TrimSpace(filepath.ToSlash(rel))
	if rel == "" || strings.EqualFold(rel, "item.json") || strings.ContainsAny(rel, "\\:\x00") {
		return ""
	}
	clean := cleanManifestRel(rel)
	if clean == "" || clean == "." || clean == ".." ||
		strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") ||
		filepath.IsAbs(filepath.FromSlash(clean)) {
		return ""
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || storage.IsTempName(seg) {
			return ""
		}
	}
	return clean
}

func indexMediaByPath(meta ItemMetadata) map[string]MediaFile {
	out := make(map[string]MediaFile, len(meta.Media))
	for _, mf := range meta.Media {
		clean := nonTempRelPath(mf.Path)
		if clean == "" {
			continue
		}
		mf.Path = clean
		out[strings.ToLower(clean)] = mf
	}
	return out
}

func appendUniqueMediaFile(out []MediaFile, seen map[string]bool, byPath map[string]MediaFile, rel, fallbackRole string, bytes int64, sha string) []MediaFile {
	clean := nonTempRelPath(rel)
	if clean == "" {
		return out
	}
	key := strings.ToLower(clean)
	if seen[key] {
		return out
	}
	seen[key] = true
	if mf, ok := byPath[key]; ok {
		if mf.Bytes == 0 && bytes > 0 {
			mf.Bytes = bytes
		}
		if mf.SHA256 == "" && sha != "" {
			mf.SHA256 = sha
		}
		return append(out, mf)
	}
	return append(out, MediaFile{
		Role:   fallbackRole,
		Path:   clean,
		Bytes:  bytes,
		SHA256: sha,
	})
}

func registeredPlayableVideoFiles(meta ItemMetadata) []MediaFile {
	byPath := indexMediaByPath(meta)
	seen := make(map[string]bool)
	var out []MediaFile
	for _, p := range meta.Parts {
		out = appendUniqueMediaFile(out, seen, byPath, p.File, "video", 0, "")
	}
	if meta.DouyinVideo != nil {
		out = appendUniqueMediaFile(out, seen, byPath, meta.DouyinVideo.File, "video", 0, "")
	}
	if strings.EqualFold(strings.TrimSpace(meta.Site), "weibo") && meta.Music != nil && strings.TrimSpace(meta.Music.File) != "" {
		out = appendUniqueMediaFile(out, seen, byPath, meta.Music.File, "audio", 0, "")
	}
	for _, mf := range meta.Media {
		if strings.EqualFold(strings.TrimSpace(mf.Role), "video") {
			out = appendUniqueMediaFile(out, seen, byPath, mf.Path, "video", mf.Bytes, mf.SHA256)
		}
	}
	return out
}

func registeredPlayableLiveFiles(meta ItemMetadata) []MediaFile {
	byPath := indexMediaByPath(meta)
	seen := make(map[string]bool)
	var out []MediaFile
	if meta.Live != nil {
		for _, seg := range meta.Live.Segments {
			out = appendUniqueMediaFile(out, seen, byPath, seg.File, "live_segment", seg.Bytes, seg.SHA256)
		}
	}
	for _, mf := range meta.Media {
		switch strings.ToLower(strings.TrimSpace(mf.Role)) {
		case "live_segment", "video":
			out = appendUniqueMediaFile(out, seen, byPath, mf.Path, mf.Role, mf.Bytes, mf.SHA256)
		}
	}
	return out
}

func registeredPrimaryDynamicFiles(meta ItemMetadata) []MediaFile {
	byPath := indexMediaByPath(meta)
	seen := make(map[string]bool)
	var out []MediaFile
	for _, p := range meta.Parts {
		out = appendUniqueMediaFile(out, seen, byPath, p.File, "video", 0, "")
	}
	if meta.DouyinVideo != nil {
		out = appendUniqueMediaFile(out, seen, byPath, meta.DouyinVideo.File, "video", 0, "")
	}
	if meta.Music != nil {
		out = appendUniqueMediaFile(out, seen, byPath, meta.Music.File, "audio", 0, "")
	}
	for _, np := range meta.NotePages {
		out = appendUniqueMediaFile(out, seen, byPath, np.Image, "image", 0, "")
		out = appendUniqueMediaFile(out, seen, byPath, np.NoWatermark, "image_nowm", 0, "")
		out = appendUniqueMediaFile(out, seen, byPath, np.Video, "video", 0, "")
		out = appendUniqueMediaFile(out, seen, byPath, np.Motion, "motion", 0, "")
		if np.VideoInfo != nil {
			out = appendUniqueMediaFile(out, seen, byPath, np.VideoInfo.File, "video", 0, "")
		}
	}
	if meta.Article != nil {
		for _, blk := range meta.Article.Blocks {
			out = appendUniqueMediaFile(out, seen, byPath, blk.MediaRel, "image", 0, "")
		}
	}
	for _, rev := range meta.EditHistory {
		for _, rel := range rev.MediaPaths {
			out = appendUniqueMediaFile(out, seen, byPath, rel, "edit_image", 0, "")
		}
	}
	for _, mf := range meta.Media {
		switch strings.ToLower(strings.TrimSpace(mf.Role)) {
		case "video", "image", "image_nowm", "motion", "edit_image", "audio", "bgm", "live_segment", "live_photo":
			out = appendUniqueMediaFile(out, seen, byPath, mf.Path, mf.Role, mf.Bytes, mf.SHA256)
		}
	}
	return out
}

func hasKeepableDynamicText(meta ItemMetadata) bool {
	if strings.TrimSpace(meta.Text) != "" ||
		strings.TrimSpace(meta.Title) != "" ||
		strings.TrimSpace(meta.Desc) != "" ||
		meta.Origin != nil ||
		meta.Card != nil ||
		meta.Article != nil ||
		len(meta.Thread) > 0 ||
		len(meta.Videos) > 0 {
		return true
	}
	return false
}

// CanKeepLocalMeta reports whether meta carries keepable cached content based
// strictly on metadata (zero disk syscalls, safe for UI render paths and
// companion DTO mapping). Video items (kind=="video" or items targeting video
// parts) MUST register at least one non-temporary playable video file (cover
// images and .trace-* / *.part staging streams do not qualify); live items
// MUST register at least one non-temporary segment; dynamic/post/note items
// qualify when they carry primary media or saved post text/metadata.
func CanKeepLocalMeta(meta ItemMetadata, taskKind string) bool {
	if ItemTargetsVideo(meta, taskKind) {
		return len(registeredPlayableVideoFiles(meta)) > 0
	}
	if strings.EqualFold(strings.TrimSpace(meta.Kind), "live") {
		return len(registeredPlayableLiveFiles(meta)) > 0
	}
	return len(registeredPrimaryDynamicFiles(meta)) > 0 || hasKeepableDynamicText(meta)
}

func anyMediaFileVerifiedOnDisk(itemDir string, files []MediaFile) bool {
	if strings.TrimSpace(itemDir) == "" {
		return false
	}
	// Use checkHash=false (matching Store.GetItem / refreshItemFileState) so
	// interactive keep-local actions on desktop UI and companion HTTP handlers
	// perform O(1) path/symlink/regular-file/non-empty/exact-size verification
	// without synchronous full-file SHA-256 reads over multi-GB videos.
	for _, mf := range files {
		_, _, status := InspectMediaFile(itemDir, mf, false)
		if status == MediaFileExactMatch || (mf.LocallyModified && status == MediaFileContentMismatch) {
			return true
		}
	}
	return false
}

// CanKeepLocalOnDisk performs the authoritative backend check for
// KeepLocalAndDismissTask, KeepLocalAllDegradedTasks, and AcceptPartialTask:
// in addition to CanKeepLocalMeta, video/live items (and text-less dynamics)
// MUST have at least one verified non-empty playable media file on disk inside
// meta.ItemDir so an unplayable zero-MP4 partial stub can never be promoted to
// status="complete" with SkipAutoRecheck=true.
func CanKeepLocalOnDisk(meta ItemMetadata, taskKind string) bool {
	if !CanKeepLocalMeta(meta, taskKind) || strings.TrimSpace(meta.ItemDir) == "" {
		return false
	}
	if ItemTargetsVideo(meta, taskKind) {
		return anyMediaFileVerifiedOnDisk(meta.ItemDir, registeredPlayableVideoFiles(meta))
	}
	if strings.EqualFold(strings.TrimSpace(meta.Kind), "live") {
		return anyMediaFileVerifiedOnDisk(meta.ItemDir, registeredPlayableLiveFiles(meta))
	}
	if hasKeepableDynamicText(meta) {
		return true
	}
	return anyMediaFileVerifiedOnDisk(meta.ItemDir, registeredPrimaryDynamicFiles(meta))
}
