package companion

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/site"
)

func markMediaFailure(w http.ResponseWriter, stage string, err error) {
	switch {
	case os.IsNotExist(err):
		stage = "missing"
	case os.IsPermission(err):
		stage = "permission"
	}
	w.Header().Set(companionapi.HeaderMediaFailure, stage)
}

func (s *Server) handleMedia(w http.ResponseWriter, r *http.Request, rest string) {
	if !s.requireAnyLogin(w) {
		return
	}
	// rest is "<escapedKey>/<relPath...>"
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash >= len(rest)-1 {
		writeError(w, http.StatusBadRequest, companionapi.CodeBadRequest, "媒体路径不正确", nil)
		return
	}
	itemKey, err := url.PathUnescape(rest[:slash])
	if err != nil || strings.TrimSpace(itemKey) == "" {
		writeError(w, http.StatusBadRequest, companionapi.CodeBadRequest, "条目键不正确", nil)
		return
	}
	rawRel := rest[slash+1:]
	parts := strings.Split(rawRel, "/")
	unescaped := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		u, uErr := url.PathUnescape(p)
		if uErr != nil {
			writeError(w, http.StatusBadRequest, companionapi.CodeBadRequest, "相对路径不正确", nil)
			return
		}
		unescaped = append(unescaped, u)
	}
	relPath := strings.Join(unescaped, "/")
	if relPath == "" {
		writeError(w, http.StatusBadRequest, companionapi.CodeBadRequest, "缺少媒体文件相对路径", nil)
		return
	}

	// Enforce INV-08 whitelist via LibraryService.MediaPath: rejects "..", symlinks/junctions,
	// unregistered files, and cross-item traversal.
	fullPath, err := s.backend.MediaPath(itemKey, relPath)
	if err != nil {
		// Never leak full local filesystem paths in errors (NFR-MOB-SEC-003).
		markMediaFailure(w, "lookup", err)
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "媒体文件不可访问或不存在", nil)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	// List thumbnails must never silently consume a full-size transfer.
	if rawW := strings.TrimSpace(r.URL.Query().Get("w")); rawW != "" && isResizableImageExt(relPath) {
		maxEdge, parseErr := strconv.Atoi(rawW)
		if parseErr != nil || maxEdge <= 0 {
			writeError(w, http.StatusBadRequest, companionapi.CodeBadRequest, "缩放参数不正确", nil)
			return
		}
		if s.servePreview(w, r, itemKey, relPath, fullPath, min(maxEdge, 4096)) {
			return
		}
	}

	f, err := os.Open(fullPath)
	if err != nil {
		markMediaFailure(w, "open", err)
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "媒体文件不可读取", nil)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		markMediaFailure(w, "stat", err)
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "媒体文件不可读取", nil)
		return
	}
	ct := mediaContentType(relPath)
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	etag := mediaStrongETag(info)

	// Compress text-based assets (danmaku XML, WebVTT/SRT subtitles) on the fly when
	// the client accepts gzip and does not request a byte Range (5x-10x smaller transfers).
	if r.Header.Get("Range") == "" &&
		isCompressibleMediaExt(relPath) &&
		info.Size() >= minGzipMediaBytes &&
		info.Size() <= maxGzipMediaBytes &&
		clientAcceptsGzip(r) {
		serveGzippedTextMedia(w, r, f, ct, etag)
		return
	}

	w.Header().Set("ETag", etag)
	w.Header().Set("Accept-Ranges", "bytes")
	// http.ServeContent handles Range, If-Range (with strong ETag), Content-Length, and HEAD.
	http.ServeContent(w, r, filepath.Base(relPath), info.ModTime(), f)
}

func mediaStrongETag(info os.FileInfo) string {
	return fmt.Sprintf(`"%x-%x"`, info.Size(), info.ModTime().UnixNano())
}

// servePreview permits an original fallback only for an opened large image.
func (s *Server) servePreview(w http.ResponseWriter, r *http.Request, key, rel, path string, edge int) bool {
	if s.thumbs != nil {
		data, err := s.thumbs.GetOrBuildContext(r.Context(), key, rel, path, edge)
		if r.Context().Err() != nil {
			return true
		}
		if err == nil {
			w.Header().Set("Content-Type", "image/jpeg")
			http.ServeContent(w, r, "thumb.jpg", time.Time{}, bytes.NewReader(data))
			return true
		}
	}
	if edge > 480 {
		return false
	}
	markMediaFailure(w, "resize", nil)
	writeError(w, http.StatusUnprocessableEntity, companionapi.CodeBadRequest, "无法生成缩略图", nil)
	return true
}

func (s *Server) handleAvatar(w http.ResponseWriter, r *http.Request, rest string) {
	if !s.requireAnyLogin(w) {
		return
	}
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 || slash >= len(rest)-1 {
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "头像不存在", nil)
		return
	}
	siteID, err1 := url.PathUnescape(rest[:slash])
	uid, err2 := url.PathUnescape(rest[slash+1:])
	if err1 != nil || err2 != nil || strings.TrimSpace(siteID) == "" || strings.TrimSpace(uid) == "" {
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "头像不存在", nil)
		return
	}
	if !site.ID(strings.ToLower(strings.TrimSpace(siteID))).Valid() {
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "头像不存在", nil)
		return
	}
	avatarPath := s.backend.AccountAvatarPath(strings.ToLower(strings.TrimSpace(siteID)), strings.TrimSpace(uid))
	if strings.TrimSpace(avatarPath) == "" {
		markMediaFailure(w, "lookup", nil)
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "头像不存在", nil)
		return
	}
	if r.URL.Query().Get("w") == "128" {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		s.servePreview(w, r, "avatar:"+siteID+":"+uid, "avatar", avatarPath, 128)
		return
	}
	f, err := os.Open(avatarPath)
	if err != nil {
		markMediaFailure(w, "open", err)
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "头像不存在", nil)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		markMediaFailure(w, "stat", err)
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "头像不存在", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "image/png")
	http.ServeContent(w, r, "avatar.png", info.ModTime(), f)
}

func mediaContentType(relPath string) string {
	switch strings.ToLower(filepath.Ext(relPath)) {
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".m4a":
		return "audio/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".flac":
		return "audio/flac"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".vtt":
		return "text/vtt; charset=utf-8"
	case ".srt":
		return "text/plain; charset=utf-8"
	case ".xml":
		return "application/xml; charset=utf-8"
	default:
		return ""
	}
}
