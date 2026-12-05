package download

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	_ "golang.org/x/image/webp"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

const (
	// QuarantineNoticeSourceAutoSwapFallback identifies quarantine notices
	// emitted when commitStagedItemSwap's automatic fallback quarantines an
	// un-replaced V1 file that could not be restored/registered cleanly.
	QuarantineNoticeSourceAutoSwapFallback = "auto_swap_fallback"

	// QuarantineNoticeSourceLocallyModified identifies quarantine notices
	// emitted when a locally-modified (hash-mismatched) valid local file is
	// quarantined prior to replacement by a verified remote file.
	QuarantineNoticeSourceLocallyModified = "locally_modified_replace"

	maxProbeImageDecodePixels = 100_000_000
)

// QuarantineNotice carries strictly sanitized quarantine metadata (zero URLs,
// query strings, credentials, or local absolute paths) from download-layer
// swap guards into self-heal.json and Tasks › 待处理.
type QuarantineNotice struct {
	ItemKey       string
	Site          string
	Kind          string
	Title         string
	QuarantineDir string
	Files         []string
	Reason        string
	Source        string
}

// SetQuarantineNoticeHandler registers an optional callback invoked when the
// download layer moves an un-replaced V1 file or locally-modified file into
// ".trace-quarantine-*" so service can record it in self-heal.json.
func (m *Manager) SetQuarantineNoticeHandler(fn func(QuarantineNotice)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onQuarantineNotice = fn
	m.mu.Unlock()
}

func (m *Manager) emitQuarantineNotice(n QuarantineNotice) {
	if m == nil {
		return
	}
	n = sanitizeDownloadQuarantineNotice(n)
	if n.ItemKey == "" || n.QuarantineDir == "" || len(n.Files) == 0 {
		return
	}
	m.mu.Lock()
	fn := m.onQuarantineNotice
	m.mu.Unlock()
	if fn != nil {
		fn(n)
	}
}

func sanitizeDownloadQuarantineNotice(in QuarantineNotice) QuarantineNotice {
	canonKey, ok := library.ValidateCanonicalItemKey(in.ItemKey)
	if !ok {
		return QuarantineNotice{}
	}
	parts := strings.SplitN(canonKey, ":", 3)
	if len(parts) != 3 {
		return QuarantineNotice{}
	}
	qDir := strings.TrimSpace(in.QuarantineDir)
	if qDir == "" || strings.ContainsAny(qDir, "/\\:\x00?#&=") || strings.Contains(qDir, "..") || !library.IsQuarantineDirName(qDir) {
		return QuarantineNotice{}
	}
	seen := make(map[string]bool, len(in.Files))
	cleanFiles := make([]string, 0, len(in.Files))
	for _, raw := range in.Files {
		rel := strings.TrimSpace(filepath.ToSlash(raw))
		if rel == "" || strings.Contains(rel, "://") || strings.ContainsAny(rel, "\\:\x00?#&=") || strings.Contains(rel, "..") {
			continue
		}
		clean := path.Clean(strings.TrimLeft(rel, "/"))
		if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
			continue
		}
		lk := strings.ToLower(clean)
		if seen[lk] {
			continue
		}
		seen[lk] = true
		cleanFiles = append(cleanFiles, clean)
	}
	if len(cleanFiles) == 0 {
		return QuarantineNotice{}
	}
	title := sanitizeConflictText(in.Title, 160)
	if title == "" {
		title = parts[1]
	}
	reason := sanitizeConflictText(in.Reason, 240)
	if reason == "" {
		reason = "自动替换已将原本地文件移入条目隔离目录（未删除）"
	}
	src := strings.ToLower(strings.TrimSpace(in.Source))
	if src == "" {
		src = QuarantineNoticeSourceAutoSwapFallback
	}
	return QuarantineNotice{
		ItemKey:       canonKey,
		Site:          parts[0],
		Kind:          parts[1],
		Title:         title,
		QuarantineDir: qDir,
		Files:         cleanFiles,
		Reason:        reason,
		Source:        src,
	}
}

// LocalMediaProbe captures the verified on-disk metadata of a decodable media
// file whose size or SHA-256 differs from item.json (e.g. locally edited media).
type LocalMediaProbe struct {
	Bytes       int64
	SHA256      string
	Width       int
	Height      int
	DurationSec float64
	Bitrate     int64
	FPS         int
	Codec       string
}

// ProbeOnDiskMedia inspects an existing regular file on disk in read-only mode
// and reports whether it decodes as valid media for its manifest role/extension
// (rejecting corrupt, truncated, encrypted, or Weibo expired placeholder files).
func ProbeOnDiskMedia(
	ctx context.Context,
	meta library.ItemMetadata,
	mf library.ManifestFile,
	fullPath string,
	actualBytes int64,
	actualSHA string,
) (LocalMediaProbe, bool) {
	if actualBytes <= 0 {
		info, err := os.Lstat(fullPath)
		if err != nil || library.IsLinkLike(info.Mode()) || !info.Mode().IsRegular() || info.Size() <= 0 {
			return LocalMediaProbe{}, false
		}
		actualBytes = info.Size()
	}
	if actualSHA == "" {
		shaHex, sz, err := hashFileSHA256(fullPath)
		if err != nil || sz <= 0 || shaHex == "" {
			return LocalMediaProbe{}, false
		}
		actualBytes = sz
		actualSHA = shaHex
	}
	role := strings.ToLower(strings.TrimSpace(mf.Role))
	ext := strings.ToLower(filepath.Ext(mf.Path))
	if ext == "" {
		ext = strings.ToLower(filepath.Ext(fullPath))
	}

	switch {
	case role == "image" || role == "image_nowm" || role == "cover" || role == "edit_image" ||
		ext == ".jpg" || ext == ".jpeg" || ext == ".png" || ext == ".gif" || ext == ".webp" || ext == ".avif" || ext == ".heic":
		return probeImageFileOnDisk(meta, mf, fullPath, actualBytes, actualSHA)
	case role == "video" || role == "motion" || role == "live_segment" ||
		ext == ".mp4" || ext == ".m4v" || ext == ".mov":
		return probeMP4VideoFileOnDisk(ctx, fullPath, actualBytes, actualSHA)
	case role == "audio" || ext == ".m4a" || ext == ".mp3" || ext == ".flac" || ext == ".wav" || ext == ".aac":
		return probeAudioFileOnDisk(ctx, fullPath, ext, actualBytes, actualSHA)
	case role == "danmaku" || ext == ".xml":
		return probeXMLFileOnDisk(fullPath, actualBytes, actualSHA)
	case role == "subtitle" || ext == ".vtt" || ext == ".srt":
		return probeSubtitleFileOnDisk(fullPath, ext, actualBytes, actualSHA)
	case role == "snapshot" || ext == ".json":
		return probeJSONFileOnDisk(fullPath, actualBytes, actualSHA)
	default:
		return LocalMediaProbe{}, false
	}
}

func probeImageFileOnDisk(
	meta library.ItemMetadata,
	mf library.ManifestFile,
	fullPath string,
	actualBytes int64,
	actualSHA string,
) (LocalMediaProbe, bool) {
	// Determine GIF slot strictly from manifest slot semantics (Media[].GIF,
	// NotePages[].GIF / Kind=="gif", or explicit .gif/format=gif source URL),
	// matching image_guard_fallback.go — NEVER from filepath.Ext(mf.Path) alone,
	// so Sina's 480x360/360x480 grayscale placeholder GIF stored as images/01.gif
	// on a non-GIF Weibo slot is properly rejected rather than adopted.
	normPath := strings.ToLower(filepath.ToSlash(strings.TrimSpace(mf.Path)))
	isGIFSlot := false
	requestedURL := ""
	for _, m := range meta.Media {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(m.Path))) == normPath {
			if m.GIF {
				isGIFSlot = true
			}
			if requestedURL == "" && strings.TrimSpace(m.Source) != "" {
				requestedURL = strings.TrimSpace(m.Source)
			}
		}
	}
	for _, np := range meta.NotePages {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.Image))) == normPath ||
			strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.Cover))) == normPath {
			if np.GIF || strings.EqualFold(strings.TrimSpace(np.Kind), "gif") {
				isGIFSlot = true
			}
		}
	}
	if site.URLExplicitlyNamesGIFImage(requestedURL) {
		isGIFSlot = true
	}
	if isGIFSlot && urlHasStaticImageExt(requestedURL) {
		isGIFSlot = false
	}
	// Apply site-scoped expired-placeholder heuristic (#293) with source URL so
	// both Signal 1 (non-GIF URL returning static GIF) and Signal 3 (Weibo
	// non-GIF slot 480x360/360x480 grayscale placeholder GIF) stay active.
	sniffedExt, _, _, valid := site.ValidateExistingImageFileForSite(site.ID(meta.Site), fullPath, requestedURL, 0, 0, isGIFSlot)
	if !valid {
		return LocalMediaProbe{}, false
	}
	var w, h int
	switch sniffedExt {
	case ".jpg", ".png", ".gif", ".webp":
		f, err := os.Open(fullPath)
		if err != nil {
			return LocalMediaProbe{}, false
		}
		defer f.Close()
		cfg, _, err := image.DecodeConfig(f)
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxProbeImageDecodePixels {
			return LocalMediaProbe{}, false
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return LocalMediaProbe{}, false
		}
		if _, _, err := image.Decode(f); err != nil {
			return LocalMediaProbe{}, false
		}
		w, h = cfg.Width, cfg.Height
	default:
		if dw, dh, ok := DecodeImageDimensions(fullPath); ok {
			w, h = dw, dh
		}
	}
	return LocalMediaProbe{
		Bytes:  actualBytes,
		SHA256: actualSHA,
		Width:  w,
		Height: h,
	}, true
}

func probeMP4VideoFileOnDisk(ctx context.Context, fullPath string, actualBytes int64, actualSHA string) (LocalMediaProbe, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	summary, err := InspectMP4StructureContext(ctx, fullPath)
	if err != nil || summary.FileBytes <= 0 || summary.DurationSec <= 0 {
		return LocalMediaProbe{}, false
	}
	if !slices.Contains(summary.Handlers, "vide") {
		return LocalMediaProbe{}, false
	}
	for _, c := range summary.Codecs {
		lc := strings.ToLower(strings.TrimSpace(c))
		if lc == "encv" || lc == "enca" || lc == "sinf" {
			return LocalMediaProbe{}, false
		}
	}
	return LocalMediaProbe{
		Bytes:       actualBytes,
		SHA256:      actualSHA,
		Width:       summary.Width,
		Height:      summary.Height,
		DurationSec: summary.DurationSec,
		Bitrate:     summary.Bitrate,
		FPS:         summary.FPS,
		Codec:       canonicalProbeMP4VideoCodec(summary.Codecs),
	}, true
}

func probeAudioFileOnDisk(ctx context.Context, fullPath, ext string, actualBytes int64, actualSHA string) (LocalMediaProbe, bool) {
	if ext == ".m4a" || ext == ".mp4" {
		if ctx == nil {
			ctx = context.Background()
		}
		summary, err := InspectMP4StructureContext(ctx, fullPath)
		if err != nil || summary.FileBytes <= 0 || summary.DurationSec <= 0 || !slices.Contains(summary.Handlers, "soun") {
			return LocalMediaProbe{}, false
		}
		return LocalMediaProbe{
			Bytes:       actualBytes,
			SHA256:      actualSHA,
			DurationSec: summary.DurationSec,
			Bitrate:     summary.Bitrate,
		}, true
	}
	f, err := os.Open(fullPath)
	if err != nil {
		return LocalMediaProbe{}, false
	}
	defer f.Close()
	var head [16]byte
	n, _ := io.ReadFull(f, head[:])
	if n < 4 {
		return LocalMediaProbe{}, false
	}
	b := head[:n]
	validHeader := false
	switch ext {
	case ".flac":
		validHeader = bytes.HasPrefix(b, []byte("fLaC"))
	case ".wav":
		validHeader = n >= 12 && bytes.HasPrefix(b, []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WAVE"))
	case ".mp3":
		validHeader = bytes.HasPrefix(b, []byte("ID3")) || (b[0] == 0xFF && (b[1]&0xE0) == 0xE0)
	case ".aac":
		validHeader = b[0] == 0xFF && (b[1]&0xF0) == 0xF0
	}
	if !validHeader {
		return LocalMediaProbe{}, false
	}
	return LocalMediaProbe{Bytes: actualBytes, SHA256: actualSHA}, true
}

func probeXMLFileOnDisk(fullPath string, actualBytes int64, actualSHA string) (LocalMediaProbe, bool) {
	f, err := os.Open(fullPath)
	if err != nil {
		return LocalMediaProbe{}, false
	}
	defer f.Close()
	dec := xml.NewDecoder(f)
	sawElement := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return LocalMediaProbe{}, false
		}
		if _, ok := tok.(xml.StartElement); ok {
			sawElement = true
		}
	}
	if !sawElement {
		return LocalMediaProbe{}, false
	}
	return LocalMediaProbe{Bytes: actualBytes, SHA256: actualSHA}, true
}

func probeSubtitleFileOnDisk(fullPath, ext string, actualBytes int64, actualSHA string) (LocalMediaProbe, bool) {
	raw, err := os.ReadFile(fullPath)
	if err != nil || len(raw) == 0 || !utf8.Valid(raw) {
		return LocalMediaProbe{}, false
	}
	trimmed := strings.TrimSpace(strings.TrimPrefix(string(raw), "\uFEFF"))
	if ext == ".vtt" && !strings.HasPrefix(trimmed, "WEBVTT") {
		return LocalMediaProbe{}, false
	}
	if ext == ".srt" && !strings.Contains(trimmed, "-->") {
		return LocalMediaProbe{}, false
	}
	return LocalMediaProbe{Bytes: actualBytes, SHA256: actualSHA}, true
}

func probeJSONFileOnDisk(fullPath string, actualBytes int64, actualSHA string) (LocalMediaProbe, bool) {
	raw, err := os.ReadFile(fullPath)
	if err != nil || len(raw) == 0 || !json.Valid(raw) {
		return LocalMediaProbe{}, false
	}
	return LocalMediaProbe{Bytes: actualBytes, SHA256: actualSHA}, true
}

func canonicalProbeMP4VideoCodec(codecs []string) string {
	for _, c := range codecs {
		lc := strings.ToLower(strings.TrimSpace(c))
		switch {
		case strings.HasPrefix(lc, "avc"):
			return "avc"
		case strings.HasPrefix(lc, "hev"), strings.HasPrefix(lc, "hvc"):
			return "hevc"
		case strings.HasPrefix(lc, "av01"):
			return "av1"
		}
	}
	return ""
}

// mediaFileIsValidOrModified reports whether file on disk either matches its
// manifest SHA-256/size exactly OR has diverged bytes yet decodes as valid
// non-placeholder media.
func mediaFileIsValidOrModified(meta library.ItemMetadata, file library.MediaFile) bool {
	if strings.TrimSpace(meta.ItemDir) == "" || strings.TrimSpace(file.Path) == "" {
		return false
	}
	if (file.Role == "image" || file.Role == "cover") && isLocalWeiboPlaceholderMedia(meta, file.Path, file.Source, file.Width, file.Height, file.GIF || notePageGIFForPath(meta, file.Path) || site.URLExplicitlyNamesGIFImage(file.Source)) {
		return false
	}
	full, actualSize, status := library.InspectMediaFile(meta.ItemDir, file, true)
	switch status {
	case library.MediaFileExactMatch:
		return true
	case library.MediaFileContentMismatch:
		mf := library.ManifestFile{Path: file.Path, Role: file.Role, Bytes: file.Bytes, SHA256: file.SHA256}
		_, ok := ProbeOnDiskMedia(context.Background(), meta, mf, full, actualSize, "")
		return ok
	default:
		return false
	}
}

// mediaIsValidOrLocallyModified reports whether rel in meta.Media is either an
// exact manifest match or a hash-mismatched valid decodable local file.
func mediaIsValidOrLocallyModified(meta library.ItemMetadata, rel string) bool {
	if rel == "" {
		return false
	}
	for _, file := range meta.Media {
		if file.Path == rel || strings.EqualFold(filepath.ToSlash(file.Path), filepath.ToSlash(rel)) {
			return mediaFileIsValidOrModified(meta, file)
		}
	}
	return false
}

// mediaSlotKey computes the canonical slot identity "(role, stemWithoutKnownExt)"
// used by commitStagedItemSwap's unified automatic fallback. Same-slot format
// upgrades such as images/01.webp -> images/01.jpg or music.mp3 -> music.flac
// share a slot key, whereas distinct roles (image vs video, image vs image_nowm)
// and subtitle formats (.vtt vs .srt) stay separate.
func mediaSlotKey(role, relPath string) string {
	r := strings.ToLower(strings.TrimSpace(role))
	clean := strings.ToLower(path.Clean(filepath.ToSlash(strings.TrimSpace(relPath))))
	if clean == "" || clean == "." {
		return ""
	}
	stem := trimKnownMediaExtForRole(r, clean)
	return r + "|" + stem
}

func trimKnownMediaExtForRole(role, cleanLowerRel string) string {
	ext := path.Ext(cleanLowerRel)
	if ext == "" {
		return cleanLowerRel
	}
	switch role {
	case "image", "cover", "image_nowm", "edit_image":
		switch ext {
		case ".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif", ".heic", ".heif", ".bmp", ".image":
			return cleanLowerRel[:len(cleanLowerRel)-len(ext)]
		}
	case "video", "motion", "live_segment":
		switch ext {
		case ".mp4", ".m4v", ".mov", ".mkv", ".webm", ".flv", ".ts":
			return cleanLowerRel[:len(cleanLowerRel)-len(ext)]
		}
	case "audio":
		switch ext {
		case ".m4a", ".mp3", ".flac", ".wav", ".aac", ".ogg", ".opus", ".m4s":
			return cleanLowerRel[:len(cleanLowerRel)-len(ext)]
		}
	}
	return cleanLowerRel
}
