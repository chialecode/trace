package download

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"os"
	"strings"

	"trace.invalid/trace/internal/site"
)

// ErrHLSPlaylistStream indicates a single-file video/audio download received an
// HLS playlist (M3U8 content type or #EXTM3U body) instead of progressive media.
// It unwraps to an Unsupported site.ErrKindUnavailable error (never ErrKindSchemaChanged)
// so callers degrade cleanly to partial without triggering site-level schema stops.
var ErrHLSPlaylistStream = errors.New("hls playlist stream unsupported")

type hlsPlaylistStreamError struct {
	siteErr *site.Error
}

func (e *hlsPlaylistStreamError) Error() string {
	if e != nil && e.siteErr != nil {
		return e.siteErr.Error()
	}
	return ErrHLSPlaylistStream.Error()
}

func (e *hlsPlaylistStreamError) Unwrap() []error {
	if e == nil || e.siteErr == nil {
		return []error{ErrHLSPlaylistStream}
	}
	return []error{ErrHLSPlaylistStream, e.siteErr}
}

func newHLSPlaylistStreamError(siteID site.ID, statusCode int, detail string) error {
	msg := WeiboHLSOnlyMissingReason
	if siteID == site.X {
		msg = XHLSOnlyMissingReason
	}
	if strings.TrimSpace(detail) != "" {
		msg = msg + " (" + strings.TrimSpace(detail) + ")"
	}
	return &hlsPlaylistStreamError{
		siteErr: &site.Error{
			Site:        siteID,
			Kind:        site.ErrKindUnavailable,
			HTTPStatus:  statusCode,
			Unsupported: true,
			Message:     msg,
		},
	}
}

// IsHLSPlaylistStreamError reports whether err is a typed HLS playlist rejection
// from single-file media sniffing.
func IsHLSPlaylistStreamError(err error) bool {
	return errors.Is(err, ErrHLSPlaylistStream)
}

func looksLikeHLSPlaylistBody(head []byte) bool {
	trimmed := bytes.TrimPrefix(head, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimLeft(trimmed, " \t\r\n")
	if len(trimmed) < len("#EXTM3U") {
		return false
	}
	if !bytes.EqualFold(trimmed[:len("#EXTM3U")], []byte("#EXTM3U")) {
		return false
	}
	if len(trimmed) == len("#EXTM3U") {
		return true
	}
	switch trimmed[len("#EXTM3U")] {
	case '\r', '\n', ' ', '\t':
		return true
	default:
		return false
	}
}

func rejectDisguisedMediaContentType(siteID site.ID, rawCT, role string, statusCode int) error {
	mediaType, _, err := mime.ParseMediaType(rawCT)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(rawCT, ";", 2)[0]))
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	isImageRole := role == "image" || role == "cover" || role == "image_nowm"
	if !isImageRole {
		switch mediaType {
		case "application/vnd.apple.mpegurl", "application/x-mpegurl", "audio/mpegurl", "audio/x-mpegurl", "video/x-flv":
			return newHLSPlaylistStreamError(siteID, statusCode, mediaType)
		}
	}
	switch mediaType {
	case "text/html", "application/xhtml+xml", "application/json", "text/json", "text/plain", "text/xml", "application/xml", "application/javascript", "text/javascript":
		return &site.Error{
			Site:       siteID,
			Kind:       site.ErrKindSchemaChanged,
			HTTPStatus: statusCode,
			Message:    fmt.Sprintf("媒体请求返回了非媒体类型 (%s)", mediaType),
		}
	}
	if isImageRole && mediaType != "" &&
		!strings.HasPrefix(mediaType, "image/") && mediaType != "application/octet-stream" {
		return &site.Error{
			Site:       siteID,
			Kind:       site.ErrKindSchemaChanged,
			HTTPStatus: statusCode,
			Message:    fmt.Sprintf("图片响应不是有效的图片类型 (%s)", mediaType),
		}
	}
	return nil
}

func looksLikeDisguisedTextBody(head []byte) bool {
	trimmed := bytes.TrimLeft(head, " \t\r\n")
	if len(trimmed) == 0 {
		return false
	}
	lower := bytes.ToLower(trimmed[:min(len(trimmed), 256)])
	if bytes.HasPrefix(lower, []byte("<!doctype html")) ||
		bytes.HasPrefix(lower, []byte("<html")) ||
		bytes.HasPrefix(lower, []byte("<head")) ||
		bytes.HasPrefix(lower, []byte("<body")) ||
		bytes.HasPrefix(lower, []byte("<?xml")) {
		return true
	}
	if trimmed[0] == '{' && (bytes.Contains(lower, []byte(`"status_code"`)) ||
		bytes.Contains(lower, []byte(`"code"`)) ||
		bytes.Contains(lower, []byte(`"error"`)) ||
		bytes.Contains(lower, []byte(`"errors"`)) ||
		bytes.Contains(lower, []byte(`"message"`)) ||
		bytes.Contains(lower, []byte(`"ok"`)) ||
		bytes.Contains(lower, []byte(`"errno"`)) ||
		bytes.Contains(lower, []byte(`"msg"`))) {
		return true
	}
	return false
}

// looksLikeWeiboPlaceholderGIF reports whether filePath (downloaded for a non-GIF Weibo image slot)
// matches Sina CDN's HTTP-200 deleted/unavailable placeholder GIF (a small single-frame static
// GIF returned instead of a 404 for purged .jpg/.png/.webp assets, typically 480x360 or 360x480 grayscale).
// Genuine multi-frame animated GIFs and non-GIF files always return false.
func looksLikeWeiboPlaceholderGIF(filePath, requestedURL string, expectedW, expectedH int) bool {
	return site.LooksLikeExpiredPlaceholderImageFileForSite(site.Weibo, filePath, requestedURL, expectedW, expectedH, false)
}

func sniffImageExtension(filePath, contentType string) (string, error) {
	return site.SniffImageExtensionFile(filePath, contentType)
}

func sniffAudioExtension(filePath, contentType string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var head [32]byte
	n, _ := io.ReadFull(f, head[:])
	b := head[:n]
	if len(b) == 0 || looksLikeDisguisedTextBody(b) {
		return "", errors.New("配乐文件不是有效的音频格式")
	}

	switch {
	case len(b) >= 3 && bytes.Equal(b[:3], []byte("ID3")):
		return ".mp3", nil
	case len(b) >= 2 && b[0] == 0xFF && (b[1]&0xF6) == 0xF0:
		return ".aac", nil
	case len(b) >= 2 && b[0] == 0xFF && (b[1]&0xE0) == 0xE0 && ((b[1]>>1)&0x03) != 0:
		return ".mp3", nil
	case len(b) >= 12 && bytes.Equal(b[4:8], []byte("ftyp")):
		return ".m4a", nil
	case len(b) >= 4 && bytes.Equal(b[:4], []byte("OggS")):
		return ".ogg", nil
	case len(b) >= 4 && bytes.Equal(b[:4], []byte("fLaC")):
		return ".flac", nil
	case len(b) >= 12 && bytes.Equal(b[:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WAVE")):
		return ".wav", nil
	case len(b) >= 4 && bytes.Equal(b[:4], []byte{0x1A, 0x45, 0xDF, 0xA3}):
		return ".webm", nil
	}

	mt, _, _ := mime.ParseMediaType(contentType)
	switch strings.ToLower(strings.TrimSpace(mt)) {
	case "audio/mpeg", "audio/mp3":
		return ".mp3", nil
	case "audio/mp4", "audio/x-m4a", "audio/m4a", "video/mp4":
		return ".m4a", nil
	case "audio/aac", "audio/aacp":
		return ".aac", nil
	case "audio/ogg", "application/ogg":
		return ".ogg", nil
	case "audio/flac":
		return ".flac", nil
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav", nil
	case "audio/webm":
		return ".webm", nil
	}
	return "", errors.New("配乐文件不是受支持的音频格式")
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func sanitizeStoredURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func summaryPrimaryVideoCodec(s MuxTrackSummary) string {
	for i, h := range s.Handlers {
		if h == "vide" && i < len(s.Codecs) {
			switch s.Codecs[i] {
			case "avc1", "avc3":
				return "avc"
			case "hvc1", "hev1":
				return "hevc"
			default:
				return s.Codecs[i]
			}
		}
	}
	return ""
}
