package companionclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/companionapi"
)

// MaxMobileAPKBytes caps downloaded mobile APK files to match the desktop
// companion server's 150 MiB limit (DEC-110).
const MaxMobileAPKBytes int64 = 150 << 20

const downloadProgressThrottle = 150 * time.Millisecond

// DownloadAPKOptions configures resumable APK download and full-file SHA-256 verification.
type DownloadAPKOptions struct {
	UpdatesDir     string // target directory (<cacheDir>/updates)
	ExpectedSHA256 string // required lowercase 64-char hex SHA-256
	ExpectedSize   int64  // optional expected total bytes (>0 when known)
	OnVerifying    func() // optional hook invoked before full-file SHA-256 verification
}

func (c *Client) candidateAddrs() []string {
	c.mu.RLock()
	active := strings.TrimSpace(c.activeAddr)
	ordered := c.record.OrderedAddrs()
	c.mu.RUnlock()

	seen := make(map[string]bool, len(ordered)+1)
	out := make([]string, 0, len(ordered)+1)
	if active != "" {
		seen[active] = true
		out = append(out, active)
	}
	for _, a := range ordered {
		a = strings.TrimSpace(a)
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
	}
	return out
}

// CheckMobileUpdate queries GET /api/v1/mobile/update over pinned TLS 1.3 using
// the device Bearer token. Because the desktop exempts this endpoint from strict
// protocol-version equality (DEC-110), it remains callable even when regular
// endpoints fail with KindProtocolMismatch.
func (c *Client) CheckMobileUpdate(ctx context.Context, abi string, currentVersionCode int64) (companionapi.MobileUpdateResponse, error) {
	addrs := c.candidateAddrs()
	if len(addrs) == 0 {
		return companionapi.MobileUpdateResponse{}, &Error{Kind: KindUnreachable}
	}

	path := companionapi.PathMobileUpdate
	q := url.Values{}
	if s := strings.TrimSpace(abi); s != "" {
		q.Set("abi", s)
	}
	if currentVersionCode > 0 {
		q.Set("currentVersionCode", strconv.FormatInt(currentVersionCode, 10))
	}
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}

	var lastErr error
	for _, addr := range addrs {
		var resp companionapi.MobileUpdateResponse
		err := c.doOneAddr(ctx, c.httpClient, addr, http.MethodGet, path, nil, nil, &resp, true, true)
		if err == nil {
			c.mu.Lock()
			c.activeAddr = addr
			c.mu.Unlock()
			resp.SHA256 = strings.ToLower(strings.TrimSpace(resp.SHA256))
			resp.CertSHA256 = strings.ToLower(strings.TrimSpace(resp.CertSHA256))
			return resp, nil
		}
		lastErr = err
		switch KindOf(err) {
		case KindCertChanged, KindUnauthorized, KindChannelMismatch, KindRateLimited, KindForbiddenSource, KindCanceled:
			return companionapi.MobileUpdateResponse{}, err
		}
	}
	if lastErr == nil {
		lastErr = &Error{Kind: KindUnreachable}
	}
	return companionapi.MobileUpdateResponse{}, lastErr
}

// DownloadMobileAPK downloads the desktop-hosted mobile APK over StreamHTTPClient()
// into <UpdatesDir>/<sha256[:16]>.apk.part with automatic Range/If-Range resumption
// and ?sha256= conflict guarding, performs full-file streaming size and SHA-256
// verification (including any resumed prefix), deletes corrupt files on failure,
// and atomically renames the verified file to <UpdatesDir>/<sha256[:16]>.apk.
//
// Canceling ctx stops the transfer cleanly while preserving the .part file for
// subsequent Range resumption.
func (c *Client) DownloadMobileAPK(
	ctx context.Context,
	opts DownloadAPKOptions,
	onProgress func(downloaded, total, speedBps int64),
) (string, error) {
	if ctx.Err() != nil {
		return "", &Error{Kind: KindCanceled, Cause: ctx.Err()}
	}
	updatesDir := strings.TrimSpace(opts.UpdatesDir)
	if updatesDir == "" {
		return "", &Error{Kind: KindServerError, Message: "更新缓存目录未就绪"}
	}
	wantSHA := strings.ToLower(strings.TrimSpace(opts.ExpectedSHA256))
	if !isValidSHA256Hex(wantSHA) {
		return "", &Error{Kind: KindServerError, Message: "安装包校验摘要无效"}
	}
	if opts.ExpectedSize < 0 || opts.ExpectedSize > MaxMobileAPKBytes {
		return "", &Error{Kind: KindServerError, Message: fmt.Sprintf("安装包大小超过 %d MiB 上限", MaxMobileAPKBytes>>20)}
	}
	addr := c.ActiveAddr()
	if addr == "" {
		return "", &Error{Kind: KindUnreachable}
	}
	if err := os.MkdirAll(updatesDir, 0o700); err != nil {
		return "", &Error{Kind: KindServerError, Message: "无法创建更新缓存目录", Cause: err}
	}

	prefix := wantSHA[:16]
	finalPath := filepath.Join(updatesDir, prefix+".apk")
	partPath := filepath.Join(updatesDir, prefix+".apk.part")

	// Fast-path: if the exact verified final APK is already on disk, reuse it.
	if fi, err := os.Lstat(finalPath); err == nil {
		if fi.Mode()&os.ModeSymlink == 0 && fi.Mode().IsRegular() && fi.Size() > 0 && fi.Size() <= MaxMobileAPKBytes {
			if sz, vErr := verifyAPKFile(finalPath, wantSHA, opts.ExpectedSize); vErr == nil {
				if onProgress != nil {
					onProgress(sz, sz, 0)
				}
				return finalPath, nil
			}
		}
		_ = os.Remove(finalPath)
	}

	// Inspect any existing .part file for Range resumption.
	var offset int64
	needHTTP := true
	if fi, err := os.Lstat(partPath); err == nil {
		switch {
		case fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular():
			_ = os.Remove(partPath)
		case fi.Size() > MaxMobileAPKBytes || (opts.ExpectedSize > 0 && fi.Size() > opts.ExpectedSize):
			_ = os.Remove(partPath)
		case opts.ExpectedSize > 0 && fi.Size() == opts.ExpectedSize:
			if opts.OnVerifying != nil {
				opts.OnVerifying()
			}
			if _, vErr := verifyAPKFile(partPath, wantSHA, opts.ExpectedSize); vErr == nil {
				needHTTP = false
			} else {
				_ = os.Remove(partPath)
			}
		case fi.Size() > 0:
			offset = fi.Size()
		}
	}

	if needHTTP {
		if err := c.downloadAPKStream(ctx, addr, wantSHA, opts.ExpectedSize, partPath, offset, onProgress); err != nil {
			return "", err
		}
		if opts.OnVerifying != nil {
			opts.OnVerifying()
		}
		if _, err := verifyAPKFile(partPath, wantSHA, opts.ExpectedSize); err != nil {
			_ = os.Remove(partPath)
			return "", err
		}
	}

	_ = os.Remove(finalPath)
	if err := os.Rename(partPath, finalPath); err != nil {
		_ = os.Remove(partPath)
		return "", &Error{Kind: KindServerError, Message: "保存校验后的安装包失败", Cause: err}
	}
	return finalPath, nil
}

func (c *Client) downloadAPKStream(
	ctx context.Context,
	addr, wantSHA string,
	expectedSize int64,
	partPath string,
	initialOffset int64,
	onProgress func(downloaded, total, speedBps int64),
) error {
	offset := initialOffset
	reqURL := "https://" + addr + companionapi.MobileUpdateAPKPath(wantSHA)
	streamCli := c.StreamHTTPClient()

	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return &Error{Kind: KindCanceled, Cause: ctx.Err()}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return ClassifyTransportError(err)
		}
		c.setCommonHeaders(req, true)
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
			req.Header.Set("If-Range", fmt.Sprintf(`"%s"`, wantSHA))
		}

		resp, err := streamCli.Do(req)
		if err != nil {
			return ClassifyTransportError(err)
		}

		if resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			_ = os.Remove(partPath)
			if offset > 0 && attempt == 0 {
				offset = 0
				continue
			}
			return classifyHTTPStatus(resp.StatusCode, resp.Header, raw, c.appVersion)
		}

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			return classifyHTTPStatus(resp.StatusCode, resp.Header, raw, c.appVersion)
		}

		if hdrSHA := strings.ToLower(strings.TrimSpace(resp.Header.Get(companionapi.HeaderAPKSHA256))); hdrSHA != "" && hdrSHA != wantSHA {
			_ = resp.Body.Close()
			_ = os.Remove(partPath)
			return &Error{
				Kind:    KindServerError,
				Status:  http.StatusConflict,
				Code:    companionapi.CodeConflict,
				Message: "电脑端的手机安装包已更新，请重新获取版本信息后再下载",
			}
		}

		total := expectedSize
		appendMode := false
		if resp.StatusCode == http.StatusPartialContent {
			start, crTotal, ok := parseAPKContentRange(resp.Header.Get("Content-Range"))
			if !ok || start != offset {
				_ = resp.Body.Close()
				_ = os.Remove(partPath)
				if attempt == 0 {
					offset = 0
					continue
				}
				return &Error{Kind: KindServerError, Message: "电脑端返回的断点续传范围不正确"}
			}
			if crTotal > 0 {
				if expectedSize > 0 && crTotal != expectedSize {
					_ = resp.Body.Close()
					_ = os.Remove(partPath)
					return &Error{Kind: KindServerError, Message: "安装包大小与版本信息不一致，请重新检查更新"}
				}
				total = crTotal
			}
			appendMode = true
		} else {
			// 200 OK: full stream from byte 0 (even if we requested Range).
			offset = 0
			appendMode = false
			if resp.ContentLength > 0 {
				if expectedSize > 0 && resp.ContentLength != expectedSize {
					_ = resp.Body.Close()
					_ = os.Remove(partPath)
					return &Error{Kind: KindServerError, Message: "安装包大小与版本信息不一致，请重新检查更新"}
				}
				total = resp.ContentLength
			}
		}
		if total > MaxMobileAPKBytes {
			_ = resp.Body.Close()
			_ = os.Remove(partPath)
			return &Error{Kind: KindServerError, Message: fmt.Sprintf("安装包大小超过 %d MiB 上限", MaxMobileAPKBytes>>20)}
		}

		var f *os.File
		if appendMode {
			f, err = os.OpenFile(partPath, os.O_WRONLY, 0o600)
			if err == nil {
				if _, sErr := f.Seek(offset, io.SeekStart); sErr != nil {
					_ = f.Close()
					err = sErr
				} else if tErr := f.Truncate(offset); tErr != nil {
					_ = f.Close()
					err = tErr
				}
			}
		} else {
			f, err = os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		}
		if err != nil {
			_ = resp.Body.Close()
			return &Error{Kind: KindServerError, Message: "无法写入本地更新缓存文件", Cause: err}
		}

		writeErr := copyAPKWithProgress(ctx, resp.Body, f, offset, total, onProgress)
		closeFileErr := f.Close()
		_ = resp.Body.Close()
		if writeErr != nil {
			if ce, ok := writeErr.(*Error); ok && ce.Code == "size_overflow" {
				_ = os.Remove(partPath)
			}
			return writeErr
		}
		if closeFileErr != nil {
			return &Error{Kind: KindServerError, Message: "保存安装包缓存失败", Cause: closeFileErr}
		}
		return nil
	}

	return &Error{Kind: KindServerError, Message: "下载安装包失败，请重试"}
}

func copyAPKWithProgress(
	ctx context.Context,
	src io.Reader,
	dst *os.File,
	offset, total int64,
	onProgress func(downloaded, total, speedBps int64),
) error {
	bufPtr := fetchReadBufPool.Get().(*[]byte)
	defer fetchReadBufPool.Put(bufPtr)
	buf := *bufPtr

	downloaded := offset
	now := time.Now()
	windowStart := now
	var windowBytes int64
	var speedBps int64
	lastEmit := now

	if onProgress != nil {
		onProgress(downloaded, total, 0)
	}

	for {
		if ctx.Err() != nil {
			return &Error{Kind: KindCanceled, Cause: ctx.Err()}
		}
		nr, rErr := src.Read(buf)
		if nr > 0 {
			nextDownloaded := downloaded + int64(nr)
			if nextDownloaded > MaxMobileAPKBytes || (total > 0 && nextDownloaded > total) {
				return &Error{Kind: KindServerError, Code: "size_overflow", Message: "安装包实际大小超出预期，已中止下载"}
			}
			nw, wErr := dst.Write(buf[:nr])
			if wErr != nil {
				return &Error{Kind: KindServerError, Message: "写入安装包缓存失败（请检查存储空间）", Cause: wErr}
			}
			if nw != nr {
				return &Error{Kind: KindServerError, Message: "写入安装包缓存不完整"}
			}
			downloaded = nextDownloaded
			windowBytes += int64(nw)

			t := time.Now()
			if onProgress != nil && t.Sub(lastEmit) >= downloadProgressThrottle {
				if dt := t.Sub(windowStart).Seconds(); dt >= 0.05 {
					speedBps = int64(float64(windowBytes) / dt)
				}
				if t.Sub(windowStart) >= time.Second {
					windowStart = t
					windowBytes = 0
				}
				onProgress(downloaded, total, speedBps)
				lastEmit = t
			}
		}
		if rErr == io.EOF {
			if total > 0 && downloaded < total {
				return ClassifyTransportError(io.ErrUnexpectedEOF)
			}
			if onProgress != nil {
				if dt := time.Since(windowStart).Seconds(); dt >= 0.05 && windowBytes > 0 {
					speedBps = int64(float64(windowBytes) / dt)
				}
				onProgress(downloaded, total, speedBps)
			}
			return nil
		}
		if rErr != nil {
			if ctx.Err() != nil {
				return &Error{Kind: KindCanceled, Cause: ctx.Err()}
			}
			return ClassifyTransportError(rErr)
		}
	}
}

func verifyAPKFile(path, wantSHA string, expectedSize int64) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, &Error{Kind: KindServerError, Message: "无法读取已下载的安装包", Cause: err}
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return 0, &Error{Kind: KindServerError, Message: "安装包缓存文件无效"}
	}
	if fi.Size() <= 0 || fi.Size() > MaxMobileAPKBytes {
		return 0, &Error{Kind: KindServerError, Message: "安装包大小异常，已清理损坏文件"}
	}
	if expectedSize > 0 && fi.Size() != expectedSize {
		return 0, &Error{Kind: KindServerError, Message: "安装包大小校验失败，已清理损坏文件，请重试下载"}
	}

	h := sha256.New()
	bufPtr := fetchReadBufPool.Get().(*[]byte)
	defer fetchReadBufPool.Put(bufPtr)
	n, err := io.CopyBuffer(h, io.LimitReader(f, MaxMobileAPKBytes+1), *bufPtr)
	if err != nil {
		return 0, &Error{Kind: KindServerError, Message: "校验安装包完整性失败", Cause: err}
	}
	if n != fi.Size() || (expectedSize > 0 && n != expectedSize) {
		return 0, &Error{Kind: KindServerError, Message: "安装包大小校验失败，已清理损坏文件，请重试下载"}
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if gotSHA != wantSHA {
		return 0, &Error{Kind: KindServerError, Message: "安装包 SHA-256 校验失败，已清理损坏文件，请重试下载"}
	}
	return n, nil
}

func parseAPKContentRange(hdr string) (start, total int64, ok bool) {
	s := strings.TrimSpace(hdr)
	rest, hasPrefix := strings.CutPrefix(s, "bytes ")
	if !hasPrefix {
		return 0, 0, false
	}
	rangePart, totalPart, hasSlash := strings.Cut(strings.TrimSpace(rest), "/")
	if !hasSlash {
		return 0, 0, false
	}
	startStr, endStr, hasDash := strings.Cut(strings.TrimSpace(rangePart), "-")
	if !hasDash {
		return 0, 0, false
	}
	st, err1 := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	en, err2 := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	if err1 != nil || err2 != nil || st < 0 || en < st {
		return 0, 0, false
	}
	totalPart = strings.TrimSpace(totalPart)
	if totalPart == "*" {
		return st, 0, true
	}
	tot, err3 := strconv.ParseInt(totalPart, 10, 64)
	if err3 != nil || tot <= en {
		return 0, 0, false
	}
	return st, tot, true
}

func isValidSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
