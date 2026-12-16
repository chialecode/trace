package companion

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/service"
)

const (
	livePreviewStreamPollInterval = 150 * time.Millisecond
	livePreviewHLSWindowFrags     = 12
	livePreviewMaxScanBoxes       = 65536
	livePreviewScanCacheLimit     = 16
)

type fmp4FragSpan struct {
	offset int64
	length int64
}

type fmp4ScanResult struct {
	initEnd      int64
	committedEnd int64
	frags        []fmp4FragSpan
	unsupported  bool
}

type cachedLiveScan struct {
	hdr0        [16]byte
	hasHdr0     bool
	modTimeNano int64
	diskLimit   int64
	res         fmp4ScanResult
	lastUsed    time.Time
}

var (
	liveScanMu    sync.Mutex
	liveScanCache = make(map[string]cachedLiveScan)
)

// scanLiveFMP4 scans complete top-level ISO BMFF boxes in f up to diskLimit
// (ftyp + moov init segment, followed by complete moof + mdat fragment pairs).
// Any incomplete trailing box is excluded so clients never receive truncated boxes.
func scanLiveFMP4(f *os.File, diskLimit int64) (fmp4ScanResult, error) {
	return scanLiveFMP4From(f, 0, diskLimit, fmp4ScanResult{})
}

// scanLiveFMP4From scans top-level ISO BMFF boxes starting at startOff, continuing
// incrementally from prev when startOff >= prev.initEnd > 0.
func scanLiveFMP4From(f *os.File, startOff, diskLimit int64, prev fmp4ScanResult) (fmp4ScanResult, error) {
	if diskLimit < 16 {
		return fmp4ScanResult{}, nil
	}

	var res fmp4ScanResult
	var off int64
	var seenFtyp bool
	var seenMoov bool
	if startOff > 0 && prev.initEnd > 0 && startOff >= prev.initEnd && startOff <= diskLimit && !prev.unsupported {
		res = fmp4ScanResult{
			initEnd:      prev.initEnd,
			committedEnd: prev.committedEnd,
			frags:        append([]fmp4FragSpan(nil), prev.frags...),
		}
		off = startOff
		seenFtyp = true
		seenMoov = true
	}

	var pendingMoofStart int64 = -1
	var hdr [16]byte

	for boxes := 0; boxes < livePreviewMaxScanBoxes && off+8 <= diskLimit; boxes++ {
		if _, err := f.ReadAt(hdr[:8], off); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			return res, err
		}
		// Reject raw FLV header ("FLV\x01") or obviously non-ISO-BMFF stream.
		if off == 0 && hdr[0] == 'F' && hdr[1] == 'L' && hdr[2] == 'V' {
			res.unsupported = true
			return res, nil
		}

		size32 := binary.BigEndian.Uint32(hdr[0:4])
		boxType := string(hdr[4:8])
		var boxSize int64
		var hdrLen int64 = 8
		switch size32 {
		case 0:
			// Box extends to EOF: cannot be considered complete in a growing .part file.
			return res, nil
		case 1:
			if off+16 > diskLimit {
				return res, nil
			}
			if _, err := f.ReadAt(hdr[8:16], off+8); err != nil {
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					return res, nil
				}
				return res, err
			}
			sz64 := binary.BigEndian.Uint64(hdr[8:16])
			if sz64 < 16 || sz64 > math.MaxInt64 {
				res.unsupported = true
				return res, nil
			}
			boxSize = int64(sz64)
			hdrLen = 16
		default:
			if size32 < 8 {
				res.unsupported = true
				return res, nil
			}
			boxSize = int64(size32)
		}

		if boxSize < hdrLen || off+boxSize > diskLimit {
			// Incomplete box still being flushed by recorder.
			break
		}
		if off == 0 && !isKnownInitBox(boxType) {
			res.unsupported = true
			return res, nil
		}

		nextOff := off + boxSize
		if !seenMoov {
			switch boxType {
			case "ftyp":
				seenFtyp = true
			case "moov":
				seenMoov = true
				res.initEnd = nextOff
				res.committedEnd = nextOff
			case "free", "skip", "wide", "pdin", "styp", "sidx", "meta":
				// Benign top-level container boxes before moov.
			default:
				if !seenFtyp {
					res.unsupported = true
					return res, nil
				}
			}
		} else {
			switch boxType {
			case "moof":
				pendingMoofStart = off
			case "mdat":
				if pendingMoofStart >= res.initEnd {
					res.frags = append(res.frags, fmp4FragSpan{
						offset: pendingMoofStart,
						length: nextOff - pendingMoofStart,
					})
					res.committedEnd = nextOff
					pendingMoofStart = -1
				}
			case "styp", "sidx", "prft", "emsg", "free", "skip", "mfra":
				// Optional segment/index boxes between fragments.
				if pendingMoofStart < 0 {
					res.committedEnd = nextOff
				}
			default:
				pendingMoofStart = -1
			}
		}
		off = nextOff
	}
	return res, nil
}

func isKnownInitBox(boxType string) bool {
	switch boxType {
	case "ftyp", "styp", "moov", "free", "skip", "wide", "pdin":
		return true
	default:
		return false
	}
}

func (s *Server) effectiveLiveStagingRoot() string {
	if dir := strings.TrimSpace(s.liveStagingRoot); dir != "" {
		return dir
	}
	if s.backend != nil {
		if dataDir := strings.TrimSpace(s.backend.Locations().DataDir); dataDir != "" {
			return filepath.Join(dataDir, "cache", "live-staging")
		}
	}
	return ""
}

func pathWithinLiveRoot(root, cleanPart string) bool {
	root = strings.TrimSpace(root)
	if root == "" {
		return false
	}
	cleanRoot := filepath.Clean(root)
	rel, err := filepath.Rel(cleanRoot, cleanPart)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	// If the candidate exists on disk, ensure neither it nor any parent component
	// escapes cleanRoot via symlinks/junctions.
	if fi, err := os.Lstat(cleanPart); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return false
		}
		evalRoot, rErr := filepath.EvalSymlinks(cleanRoot)
		evalPart, pErr := filepath.EvalSymlinks(cleanPart)
		if rErr != nil || pErr != nil {
			return false
		}
		evalRel, relErr := filepath.Rel(evalRoot, evalPart)
		if relErr != nil || evalRel == "." || evalRel == ".." || strings.HasPrefix(evalRel, ".."+string(filepath.Separator)) || filepath.IsAbs(evalRel) {
			return false
		}
	}
	return true
}

func safeLivePartPath(info service.LiveRecordingPreviewInfo, stagingRoot string) (string, bool) {
	partPath := strings.TrimSpace(info.PartPath)
	if partPath == "" {
		return "", false
	}
	cleanPart := filepath.Clean(partPath)
	if !strings.HasSuffix(strings.ToLower(cleanPart), ".part") {
		return "", false
	}
	itemDir := strings.TrimSpace(info.ItemDir)
	stagingDir := strings.TrimSpace(stagingRoot)
	if itemDir == "" && stagingDir == "" {
		return "", false
	}
	if pathWithinLiveRoot(itemDir, cleanPart) || pathWithinLiveRoot(stagingDir, cleanPart) {
		return cleanPart, true
	}
	return "", false
}

func safeLiveDiskLimit(f *os.File, info service.LiveRecordingPreviewInfo) (int64, int64, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	if !st.Mode().IsRegular() {
		return 0, 0, os.ErrInvalid
	}
	limit := st.Size()
	if info.PartBytes > 0 && info.PartBytes < limit {
		limit = info.PartBytes
	}
	return limit, st.ModTime().UnixNano(), nil
}

func (s *Server) lookupLivePreview(w http.ResponseWriter, r *http.Request, recKey string) (service.LiveRecordingPreviewInfo, string, bool) {
	info, ok := s.backend.LiveRecordingPreview(recKey)
	if !ok {
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "找不到对应的直播录制", nil)
		return service.LiveRecordingPreviewInfo{}, "", false
	}
	if !info.Recording {
		writeError(w, http.StatusNotFound, companionapi.CodeNotFound, "直播录制已结束，请在媒体库中查看回放", nil)
		return service.LiveRecordingPreviewInfo{}, "", false
	}
	if !info.PreviewSupported || info.AudioOnly {
		writeError(w, http.StatusBadRequest, companionapi.CodeUnsupported, firstNonEmpty(info.PreviewReason, "这场录制暂不支持实时预览"), nil)
		return service.LiveRecordingPreviewInfo{}, "", false
	}
	if rawPart := strings.TrimSpace(r.URL.Query().Get("part")); rawPart != "" {
		wantPart, err := strconv.Atoi(rawPart)
		if err != nil || wantPart <= 0 {
			writeError(w, http.StatusBadRequest, companionapi.CodeBadRequest, "分段编号不正确", nil)
			return service.LiveRecordingPreviewInfo{}, "", false
		}
		if info.PartIndex > 0 && wantPart != info.PartIndex {
			writeError(w, http.StatusConflict, companionapi.CodeConflict, "录制已切换到新分段，请重新加载预览", nil)
			return service.LiveRecordingPreviewInfo{}, "", false
		}
	}
	partPath, pathOK := safeLivePartPath(info, s.effectiveLiveStagingRoot())
	if !info.PartReady || !pathOK {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, companionapi.CodeUnavailable, firstNonEmpty(info.PreviewReason, "等待首个直播分片写入"), nil)
		return service.LiveRecordingPreviewInfo{}, "", false
	}
	return info, partPath, true
}

func (s *Server) handleLiveRecordingPreview(w http.ResponseWriter, r *http.Request, recKey string) {
	if !s.requireAnyLogin(w) {
		return
	}
	info, partPath, ok := s.lookupLivePreview(w, r, recKey)
	if !ok {
		return
	}

	scan, err := scanLivePartSnapshot(partPath, info)
	if err != nil {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, companionapi.CodeUnavailable, "录制分段暂不可读取，请稍后重试", nil)
		return
	}
	if scan.unsupported {
		writeError(w, http.StatusBadRequest, companionapi.CodeUnsupported, "这场录制格式暂不支持实时预览", nil)
		return
	}
	if scan.initEnd == 0 || scan.committedEnd <= scan.initEnd {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, companionapi.CodeUnavailable, firstNonEmpty(info.PreviewReason, "等待首个直播分片写入"), nil)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "video/mp4")
	if info.PartIndex > 0 {
		w.Header().Set(companionapi.HeaderLivePart, strconv.Itoa(info.PartIndex))
	}
	w.Header().Set(companionapi.HeaderLiveBytes, strconv.FormatInt(scan.committedEnd, 10))

	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("mode")), "stream") && r.Method == http.MethodGet {
		s.streamLivePartContinuous(w, r, recKey, info, partPath, scan.committedEnd)
		return
	}

	// Default Range-capable read-only snapshot over complete fMP4 boxes.
	// Open-read-close per HTTP request so zero file handles stay held between reads.
	f, err := openSharedReadFile(partPath)
	if err != nil {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, companionapi.CodeUnavailable, "录制分段暂不可读取，请稍后重试", nil)
		return
	}
	defer f.Close()

	w.Header().Set("Accept-Ranges", "bytes")
	sr := io.NewSectionReader(f, 0, scan.committedEnd)
	name := fmt.Sprintf("live-part-%d.mp4", info.PartIndex)
	http.ServeContent(w, r, name, time.Time{}, sr)
}

func scanLivePartSnapshot(partPath string, info service.LiveRecordingPreviewInfo) (fmp4ScanResult, error) {
	f, err := openSharedReadFile(partPath)
	if err != nil {
		return fmp4ScanResult{}, err
	}
	defer f.Close()
	limit, modNano, err := safeLiveDiskLimit(f, info)
	if err != nil {
		return fmp4ScanResult{}, err
	}
	cleanKey := filepath.Clean(partPath)
	if limit < 16 {
		deleteLiveScanCache(cleanKey)
		return fmp4ScanResult{}, nil
	}

	var hdr0 [16]byte
	if _, err := f.ReadAt(hdr0[:], 0); err != nil {
		deleteLiveScanCache(cleanKey)
		return scanLiveFMP4(f, limit)
	}

	liveScanMu.Lock()
	cached, ok := liveScanCache[cleanKey]
	liveScanMu.Unlock()

	if ok && cached.hasHdr0 && cached.hdr0 == hdr0 && !cached.res.unsupported && cached.res.initEnd > 0 {
		if limit == cached.diskLimit && modNano == cached.modTimeNano {
			return cloneScanResult(cached.res), nil
		}
		if limit > cached.diskLimit && cached.res.committedEnd >= cached.res.initEnd && cached.res.committedEnd <= limit {
			updated, sErr := scanLiveFMP4From(f, cached.res.committedEnd, limit, cached.res)
			if sErr != nil {
				return fmp4ScanResult{}, sErr
			}
			storeLiveScanCache(cleanKey, cachedLiveScan{
				hdr0:        hdr0,
				hasHdr0:     true,
				modTimeNano: modNano,
				diskLimit:   limit,
				res:         cloneScanResult(updated),
				lastUsed:    time.Now(),
			})
			return updated, nil
		}
	}

	res, err := scanLiveFMP4(f, limit)
	if err != nil {
		return fmp4ScanResult{}, err
	}
	if !res.unsupported && res.initEnd > 0 {
		storeLiveScanCache(cleanKey, cachedLiveScan{
			hdr0:        hdr0,
			hasHdr0:     true,
			modTimeNano: modNano,
			diskLimit:   limit,
			res:         cloneScanResult(res),
			lastUsed:    time.Now(),
		})
	} else {
		deleteLiveScanCache(cleanKey)
	}
	return res, nil
}

func deleteLiveScanCache(key string) {
	liveScanMu.Lock()
	delete(liveScanCache, key)
	liveScanMu.Unlock()
}

func cloneScanResult(in fmp4ScanResult) fmp4ScanResult {
	out := in
	if len(in.frags) > 0 {
		out.frags = append([]fmp4FragSpan(nil), in.frags...)
	}
	return out
}

func storeLiveScanCache(key string, entry cachedLiveScan) {
	liveScanMu.Lock()
	defer liveScanMu.Unlock()
	if len(liveScanCache) >= livePreviewScanCacheLimit {
		if _, exists := liveScanCache[key]; !exists {
			var oldestKey string
			var oldestTime time.Time
			for k, v := range liveScanCache {
				if oldestKey == "" || v.lastUsed.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.lastUsed
				}
			}
			if oldestKey != "" {
				delete(liveScanCache, oldestKey)
			}
		}
	}
	liveScanCache[key] = entry
}

// streamLivePartContinuous streams complete fMP4 fragments continuously as they are
// committed to the active .part file. Between polls the file handle is closed so
// Windows finalization (os.Rename / os.Remove) is never blocked, and client disconnect,
// recording stop, or part rotation terminates the stream immediately.
func (s *Server) streamLivePartContinuous(
	w http.ResponseWriter,
	r *http.Request,
	recKey string,
	initial service.LiveRecordingPreviewInfo,
	partPath string,
	initialEnd int64,
) {
	flusher, _ := w.(http.Flusher)
	w.WriteHeader(http.StatusOK)

	bufPtr := mediaCopyBufPool.Get().(*[]byte)
	defer mediaCopyBufPool.Put(bufPtr)

	var sent int64
	copyChunk := func(end int64) bool {
		if end <= sent {
			return true
		}
		f, err := openSharedReadFile(partPath)
		if err != nil {
			return false
		}
		n, copyErr := io.CopyBuffer(w, io.NewSectionReader(f, sent, end-sent), *bufPtr)
		_ = f.Close()
		sent += n
		if flusher != nil && n > 0 {
			flusher.Flush()
		}
		return copyErr == nil
	}

	if !copyChunk(initialEnd) {
		return
	}

	ticker := time.NewTicker(livePreviewStreamPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			cur, ok := s.backend.LiveRecordingPreview(recKey)
			if !ok || !cur.Recording || cur.PartIndex != initial.PartIndex || filepath.Clean(cur.PartPath) != partPath {
				return
			}
			scan, err := scanLivePartSnapshot(partPath, cur)
			if err != nil || scan.unsupported {
				return
			}
			if scan.committedEnd > sent {
				if !copyChunk(scan.committedEnd) {
					return
				}
			}
		}
	}
}

// handleLiveRecordingPreviewHLS serves an in-memory RFC 8216 v7 live fMP4 HLS playlist
// referencing byte-ranges of GET /api/v1/live/recordings/{id}/preview?part=N.
// Zero extra disk files, zero extra site requests, zero lingering file handles.
func (s *Server) handleLiveRecordingPreviewHLS(w http.ResponseWriter, r *http.Request, recKey string) {
	if !s.requireAnyLogin(w) {
		return
	}
	info, partPath, ok := s.lookupLivePreview(w, r, recKey)
	if !ok {
		return
	}
	scan, err := scanLivePartSnapshot(partPath, info)
	if err != nil {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, companionapi.CodeUnavailable, "录制分段暂不可读取，请稍后重试", nil)
		return
	}
	if scan.unsupported {
		writeError(w, http.StatusBadRequest, companionapi.CodeUnsupported, "这场录制格式暂不支持实时预览", nil)
		return
	}
	if scan.initEnd == 0 || len(scan.frags) == 0 {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, companionapi.CodeUnavailable, firstNonEmpty(info.PreviewReason, "等待首个直播分片写入"), nil)
		return
	}

	startIdx := 0
	if len(scan.frags) > livePreviewHLSWindowFrags {
		startIdx = len(scan.frags) - livePreviewHLSWindowFrags
	}
	fragDur := 2.0
	if info.PartDurationSec > 0 && len(scan.frags) > 0 {
		fragDur = info.PartDurationSec / float64(len(scan.frags))
		if fragDur < 0.5 {
			fragDur = 0.5
		} else if fragDur > 6.0 {
			fragDur = 6.0
		}
	}
	targetDur := int(math.Ceil(fragDur))
	if targetDur < 4 {
		targetDur = 4
	}

	partURI := "preview"
	if info.PartIndex > 0 {
		partURI = fmt.Sprintf("preview?part=%d", info.PartIndex)
	}

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	b.WriteString("#EXT-X-VERSION:7\n")
	fmt.Fprintf(&b, "#EXT-X-TARGETDURATION:%d\n", targetDur)
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", startIdx)
	fmt.Fprintf(&b, "#EXT-X-MAP:URI=%q,BYTERANGE=\"%d@0\"\n", partURI, scan.initEnd)
	for _, frag := range scan.frags[startIdx:] {
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n", fragDur)
		fmt.Fprintf(&b, "#EXT-X-BYTERANGE:%d@%d\n", frag.length, frag.offset)
		b.WriteString(partURI + "\n")
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl; charset=utf-8")
	if info.PartIndex > 0 {
		w.Header().Set(companionapi.HeaderLivePart, strconv.Itoa(info.PartIndex))
	}
	w.Header().Set(companionapi.HeaderLiveBytes, strconv.FormatInt(scan.committedEnd, 10))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, b.String())
	}
}

// matchLiveRecordingPreviewRoute parses "live/recordings/{id}/preview" and
// "live/recordings/{id}/preview.m3u8".
func matchLiveRecordingPreviewRoute(rel string) (recKey string, isHLS bool, ok bool) {
	if !strings.HasPrefix(rel, "live/recordings/") {
		return "", false, false
	}
	rest := strings.TrimPrefix(rel, "live/recordings/")
	switch {
	case strings.HasSuffix(rest, "/preview.m3u8"):
		rawID := strings.TrimSuffix(rest, "/preview.m3u8")
		id, err := url.PathUnescape(rawID)
		if err != nil || strings.TrimSpace(id) == "" {
			return "", true, true // matched route, invalid ID -> caller handles 400
		}
		return strings.TrimSpace(id), true, true
	case strings.HasSuffix(rest, "/preview"):
		rawID := strings.TrimSuffix(rest, "/preview")
		id, err := url.PathUnescape(rawID)
		if err != nil || strings.TrimSpace(id) == "" {
			return "", false, true
		}
		return strings.TrimSpace(id), false, true
	default:
		return "", false, false
	}
}
