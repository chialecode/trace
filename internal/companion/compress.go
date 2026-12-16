package companion

import (
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

const (
	minGzipMediaBytes = 1024
	maxGzipMediaBytes = 16 << 20
)

var gzipBestSpeedPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return w
	},
}

var mediaCopyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 256<<10)
		return &b
	},
}

// isCompressibleMediaExt reports whether relPath is a text-based companion asset
// (danmaku XML or WebVTT/SRT subtitles) that benefits substantially from gzip.
// Already-compressed binary media (MP4, JPEG, PNG, WebP, GIF, FLAC, MP3) is never gzipped.
func isCompressibleMediaExt(relPath string) bool {
	switch strings.ToLower(filepath.Ext(relPath)) {
	case ".xml", ".vtt", ".srt":
		return true
	default:
		return false
	}
}

// clientAcceptsGzip checks the Accept-Encoding header for an acceptable gzip token
// (respecting explicit q=0 opt-outs per RFC 9110 §12.5.3).
func clientAcceptsGzip(r *http.Request) bool {
	if r == nil {
		return false
	}
	for _, hdr := range r.Header.Values("Accept-Encoding") {
		for _, part := range strings.Split(hdr, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			enc, params, _ := strings.Cut(part, ";")
			if !strings.EqualFold(strings.TrimSpace(enc), "gzip") {
				continue
			}
			if params == "" {
				return true
			}
			allowed := true
			for _, p := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
				if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
					if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q <= 0 {
						allowed = false
					}
				}
			}
			if allowed {
				return true
			}
		}
	}
	return false
}

// serveGzippedTextMedia streams a compressible text media file (danmaku/subtitle)
// with gzip BestSpeed compression while strictly preserving Cache-Control: no-store.
func serveGzippedTextMedia(w http.ResponseWriter, r *http.Request, f *os.File, contentType, etag string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Vary", "Accept-Encoding")
	w.Header().Set("Content-Encoding", "gzip")
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	if etag != "" {
		w.Header().Set("ETag", gzipRepresentationETag(etag))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}

	gz := gzipBestSpeedPool.Get().(*gzip.Writer)
	gz.Reset(w)
	defer func() {
		_ = gz.Close()
		gz.Reset(io.Discard)
		gzipBestSpeedPool.Put(gz)
	}()

	bufPtr := mediaCopyBufPool.Get().(*[]byte)
	defer mediaCopyBufPool.Put(bufPtr)
	_, _ = io.CopyBuffer(gz, f, *bufPtr)
}

// gzipRepresentationETag derives a representation-specific ETag for gzipped
// responses per RFC 9110 §8.8.3.3 so compressed and identity bytes never share
// the exact same strong entity tag.
func gzipRepresentationETag(etag string) string {
	if len(etag) >= 2 && etag[len(etag)-1] == '"' {
		return etag[:len(etag)-1] + `-gz"`
	}
	return etag + "-gz"
}
