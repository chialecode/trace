package live

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/site"
)

const (
	defaultFLVConnectTimeout      = 10 * time.Second
	defaultFLVMultiConnectTimeout = 6 * time.Second
	defaultFLVIdleTimeout         = 15 * time.Second
	flvReadBufferSize             = 64 << 10 // 64 KiB buffered reader over FLV stream
)

var (
	flvConnectTimeout      = defaultFLVConnectTimeout
	flvMultiConnectTimeout = defaultFLVMultiConnectTimeout
)

func flvCandidateConnectTimeout(index, total int) time.Duration {
	if total > 1 && index < total-1 {
		if flvMultiConnectTimeout > 0 {
			return flvMultiConnectTimeout
		}
		return defaultFLVMultiConnectTimeout
	}
	if flvConnectTimeout > 0 {
		return flvConnectTimeout
	}
	return defaultFLVConnectTimeout
}

type activeFLVConn struct {
	body      io.ReadCloser
	remuxer   *FLVRemuxer
	sourceURL string
	// needsReconnMark is set on connections opened outside recordFLVPart (the
	// real_origin probe) so the first part using them still closes a pending
	// reconnect incident like a freshly opened stream would.
	needsReconnMark bool
}

func (c *activeFLVConn) Close() error {
	if c == nil || c.body == nil {
		return nil
	}
	err := c.body.Close()
	c.body = nil
	return err
}

type transportCloseReadCloser struct {
	io.ReadCloser
	tr        *http.Transport
	closeOnce sync.Once
	closeErr  error
}

func (t *transportCloseReadCloser) Close() error {
	t.closeOnce.Do(func() {
		if t.ReadCloser != nil {
			t.closeErr = t.ReadCloser.Close()
		}
		if t.tr != nil {
			t.tr.CloseIdleConnections()
		}
	})
	return t.closeErr
}

func (m *Manager) recordBilibiliFLVPart(
	ctx context.Context,
	sess *recordSession,
	urls []string,
	connPtr **activeFLVConn,
	partPath string,
) (int64, error) {
	return m.recordBilibiliFLVPartWithCallback(ctx, sess, urls, connPtr, partPath, nil)
}

func (m *Manager) recordBilibiliFLVPartWithCallback(
	ctx context.Context,
	sess *recordSession,
	urls []string,
	connPtr **activeFLVConn,
	partPath string,
	beforeCreatePart func() error,
) (int64, error) {
	allowLocal := m.client != nil && m.client.AllowLocalhost()
	spec := site.BilibiliLiveTransport(allowLocal)
	return m.recordFLVPartWithCallback(ctx, sess, spec, urls, connPtr, partPath, beforeCreatePart)
}

func (m *Manager) recordFLVPartWithTransport(
	ctx context.Context,
	sess *recordSession,
	transport site.MediaTransportSpec,
	urls []string,
	connPtr **activeFLVConn,
	partPath string,
) (written int64, result error) {
	return m.recordFLVPartWithCallback(ctx, sess, transport, urls, connPtr, partPath, nil)
}

func (m *Manager) recordFLVPartWithCallback(
	ctx context.Context,
	sess *recordSession,
	transport site.MediaTransportSpec,
	urls []string,
	connPtr **activeFLVConn,
	partPath string,
	beforeCreatePart func() error,
) (written int64, result error) {
	partBase := filepath.Base(partPath)
	m.mu.Lock()
	sess.lastPartURLCount = len(urls)
	sess.lastPartSawSlow = false
	sess.lastPartDurationSec = 0
	if *connPtr != nil {
		sess.lastPartSourceURL = (*connPtr).sourceURL
	} else if len(urls) > 0 {
		sess.lastPartSourceURL = urls[0]
	} else {
		sess.lastPartSourceURL = ""
	}
	m.mu.Unlock()
	if *connPtr == nil {
		m.mu.Lock()
		idleDur := m.flvIdleTimeout
		audioOnly := sess.audioOnly
		m.mu.Unlock()
		body, openedURL, err := openHTTPFLVStreamWithCallback(ctx, transport, urls, idleDur, func(failedURL string) {
			m.mu.Lock()
			sess.lastPartSourceURL = failedURL
			m.mu.Unlock()
			if ctx.Err() == nil {
				m.noteSessionFailedHost(sess, failedURL)
			}
		})
		if err != nil {
			return 0, err
		}
		m.mu.Lock()
		sess.lastPartSourceURL = openedURL
		m.mu.Unlock()
		m.markSessionReconnected(sess, m.now(), true, partBase)
		remuxer := NewFLVRemuxer(bufio.NewReaderSize(body, flvReadBufferSize), FLVRemuxOptions{AudioOnly: audioOnly})
		*connPtr = &activeFLVConn{
			body:      body,
			remuxer:   remuxer,
			sourceURL: openedURL,
		}
	} else if (*connPtr).needsReconnMark {
		(*connPtr).needsReconnMark = false
		m.markSessionReconnected(sess, m.now(), true, partBase)
	}

	if beforeCreatePart != nil {
		if err := beforeCreatePart(); err != nil {
			return 0, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(partPath), 0o700); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}

	cpInterval, stagedCPInterval, stagedBusyCPInterval := m.stagedCheckpointIntervals()
	m.mu.Lock()
	flvQueueMax := m.flvWriteQueueMaxBytes
	flvSyncFn := m.flvSyncFunc
	m.mu.Unlock()
	if flvQueueMax <= 0 {
		flvQueueMax = defaultFLVWriteQueueMaxBytes
	}
	diskCheckInterval := m.diskCheckIntervalDur()
	partIsStaged := m.isTrackedStagedPart(partPath)
	writer := newFLVPartWriter(m, sess, f, partPath, partBase, transport.Site, partIsStaged, cpInterval, stagedCPInterval, stagedBusyCPInterval, diskCheckInterval, flvQueueMax, flvSyncFn)

	partCtx, cancelPart := context.WithCancel(ctx)
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	connBody := (*connPtr).body
	go func() {
		defer close(watchDone)
		select {
		case <-writer.ErrCh():
			cancelPart()
			if connBody != nil {
				_ = connBody.Close()
			}
		case <-watchStop:
		case <-partCtx.Done():
		}
	}()

	finishWriter := func() (int64, error) {
		cancelPart()
		select {
		case <-watchStop:
		default:
			close(watchStop)
		}
		<-watchDone
		return writer.CloseAndWait()
	}

	defer func() {
		wBytes, ioErr := finishWriter()
		if wBytes > written {
			written = wBytes
		}
		if result == nil && ioErr != nil {
			result = ioErr
		}
	}()

	remuxer := (*connPtr).remuxer
	remuxer.SetRolloverCheck(writer.RolloverRequested)
	defer remuxer.SetRolloverCheck(nil)

	var (
		prevBytes       int64
		prevDur         float64
		lastCPCodec     string
		lastCPIncidents int
		lastCPSlow      bool
		prevCheckAt     = m.now()
	)
	_, wErr := remuxer.WritePart(partCtx, writer, func(cp FLVCheckpoint) error {
		checkNow := m.now()
		delta := cp.BytesWritten - prevBytes
		deltaDur := cp.DurationSec - prevDur
		if delta > 0 {
			m.observeFLVTransferSpeed(sess, prevCheckAt, checkNow, delta, deltaDur, partBase)
			prevBytes = cp.BytesWritten
		}
		if cp.DurationSec > prevDur {
			prevDur = cp.DurationSec
		}
		m.mu.Lock()
		firstMedia := !sess.wroteMedia && prevBytes == delta
		// Keep HTTP-FLV GOP chunk numbering isolated from HLS MEDIA-SEQUENCE tracking.
		sess.lastSequence = 0
		sess.hasSequence = false
		sess.lastSequenceAt = time.Time{}
		incCount := len(sess.incidents)
		slowActive := sess.slow.activeIdx >= 0
		if slowActive {
			sess.lastPartSawSlow = true
		}
		m.mu.Unlock()
		if firstMedia && *connPtr != nil && (*connPtr).sourceURL != "" {
			m.noteSessionHealthyHost(sess, (*connPtr).sourceURL)
		}

		codecChanged := cp.Codec != "" && cp.Codec != lastCPCodec
		incidentChanged := incCount != lastCPIncidents || slowActive != lastCPSlow
		forceCP := codecChanged || incidentChanged
		if err := writer.EnqueueCheckpoint(partCtx, cp.DurationSec, cp.Codec, forceCP); err != nil {
			return err
		}
		if cp.Codec != "" {
			lastCPCodec = cp.Codec
		}
		if forceCP {
			lastCPIncidents = incCount
			lastCPSlow = slowActive
		}
		prevCheckAt = m.now()
		return nil
	})
	wBytes, ioErr := finishWriter()
	written = wBytes
	wErr = prioritizePartWriteErr(wErr, ioErr)
	if errors.Is(wErr, errSegmentRollover) {
		m.logEvent("INFO", "live flv rollover: site=%s room=%s part=%s reason=%s",
			liveLogSite(sess), liveLogRoom(sess), partBase, segmentRolloverReason(wErr))
	}
	if wErr != nil && ioErr == nil && !errors.Is(wErr, errSegmentRollover) && ctx.Err() == nil && liveStopReason(wErr) == "" {
		if *connPtr != nil && (*connPtr).sourceURL != "" {
			m.noteSessionFailedHost(sess, (*connPtr).sourceURL)
		}
	}
	return written, wErr
}

// OpenHTTPFLVStream opens an HTTP-FLV live stream over HTTPS (or localhost in tests),
// enforcing a 10s connect/header timeout, per-read idle timeout, <=5 redirect hops (ValidateRedirectURL),
// Referer/Origin headers with Cookie stripped, and rejecting HTML/JSON disguised responses.
func OpenHTTPFLVStream(ctx context.Context, transport site.MediaTransportSpec, urls []string, idleTimeout time.Duration) (io.ReadCloser, error) {
	rc, _, err := openHTTPFLVStreamWithCallback(ctx, transport, urls, idleTimeout, nil)
	return rc, err
}

func openHTTPFLVStreamWithCallback(ctx context.Context, transport site.MediaTransportSpec, urls []string, idleTimeout time.Duration, onFail func(string)) (io.ReadCloser, string, error) {
	if idleTimeout <= 0 {
		idleTimeout = defaultFLVIdleTimeout
	}
	var cleanURLs []string
	var lastValidateErr error
	for _, u := range urls {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if err := transport.ValidateURL(u); err != nil {
			lastValidateErr = err
			if site.IsKind(err, site.ErrKindBlocked) && onFail != nil {
				onFail(u)
			}
			continue
		}
		cleanURLs = append(cleanURLs, u)
	}
	if len(cleanURLs) == 0 {
		if lastValidateErr != nil {
			return nil, "", wrapLiveEdgeBlockedError(lastValidateErr)
		}
		return nil, "", &site.Error{Site: transport.Site, Kind: site.ErrKindUnavailable, Message: "直播拉流地址列表为空"}
	}

	var lastErr error
	for idx, targetURL := range cleanURLs {
		connectTimeout := flvCandidateConnectTimeout(idx, len(cleanURLs))
		httpClient, tr := newFLVTransportClientWithTransport(transport, connectTimeout)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			tr.CloseIdleConnections()
			lastErr = &site.Error{
				Site:    transport.Site,
				Kind:    site.ErrKindNetwork,
				Message: "创建直播流请求失败",
				Err:     site.UnwrapURLError(err),
			}
			continue
		}
		transport.ApplyHeaders(req)

		resp, err := httpClient.Do(req)
		if err != nil {
			tr.CloseIdleConnections()
			var se *site.Error
			if errors.As(err, &se) {
				if site.IsRoundStop(se) {
					return nil, "", se
				}
				lastErr = wrapLiveEdgeBlockedError(se)
				if onFail != nil {
					onFail(targetURL)
				}
				continue
			}
			lastErr = &site.Error{
				Site:    transport.Site,
				Kind:    site.ErrKindNetwork,
				Message: "连接直播流节点失败",
				Err:     site.UnwrapURLError(err),
			}
			if onFail != nil {
				onFail(targetURL)
			}
			continue
		}

		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			tr.CloseIdleConnections()
			se := mapLiveHTTPStatus(transport.Site, resp.StatusCode)
			lastErr = se
			if site.IsRoundStop(se) {
				return nil, "", se
			}
			if onFail != nil {
				onFail(targetURL)
			}
			continue
		}

		ct := strings.TrimSpace(resp.Header.Get("Content-Type"))
		if badErr := checkLiveFLVContentType(transport.Site, ct); badErr != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			tr.CloseIdleConnections()
			lastErr = badErr
			if onFail != nil {
				onFail(targetURL)
			}
			continue
		}

		timeoutSec := max(1, int(idleTimeout.Seconds()))
		idleBody := site.WrapIdleReadCloser(resp.Body, idleTimeout, func() error {
			return &site.Error{
				Site:    transport.Site,
				Kind:    site.ErrKindNetwork,
				Message: fmt.Sprintf("直播流超过 %d 秒无数据返回", timeoutSec),
			}
		})
		return &transportCloseReadCloser{ReadCloser: idleBody, tr: tr}, targetURL, nil
	}
	if lastErr != nil {
		return nil, "", lastErr
	}
	return nil, "", &site.Error{Site: transport.Site, Kind: site.ErrKindNetwork, Message: "无法连接任何直播流节点"}
}

func newFLVTransportClientWithTransport(spec site.MediaTransportSpec, connectTimeout time.Duration) (*http.Client, *http.Transport) {
	client, tr := newLiveTransportClientWithTransport(spec, connectTimeout)
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	return client, tr
}

func newLiveTransportClient(spec site.MediaTransportSpec, connectTimeout time.Duration) *http.Client {
	c, _ := newLiveTransportClientWithTransport(spec, connectTimeout)
	return c
}

func newLiveTransportClientWithTransport(spec site.MediaTransportSpec, connectTimeout time.Duration) (*http.Client, *http.Transport) {
	if connectTimeout <= 0 {
		connectTimeout = defaultFLVConnectTimeout
	}
	dialer := &net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}
	guard := site.NewGuardedMediaDialer(spec.Site, spec.AllowLocalhost, dialer, "已拦截内网或回环直播流节点地址")
	tr := &http.Transport{
		Proxy:                 guard.Proxy,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          8,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   connectTimeout,
		ResponseHeaderTimeout: connectTimeout,
		DialContext:           guard.DialContext,
	}
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return &site.Error{
					Site:    spec.Site,
					Kind:    site.ErrKindBlocked,
					Message: "直播流重定向超过 5 跳上限",
				}
			}
			if err := spec.ValidateRedirectURL(req.URL.String()); err != nil {
				return err
			}
			spec.ApplyHeaders(req)
			return nil
		},
	}
	return client, tr
}

func mapLiveHTTPStatus(siteID site.ID, status int) *site.Error {
	switch status {
	case http.StatusUnauthorized:
		return &site.Error{Site: siteID, Kind: site.ErrKindAuthRequired, HTTPStatus: status, Message: "直播拉流需要有效登录凭证 (401)"}
	case http.StatusPreconditionFailed:
		return &site.Error{Site: siteID, Kind: site.ErrKindRiskControl, HTTPStatus: status, Message: "直播请求触发风控 (412)，已停止录制"}
	case http.StatusTooManyRequests:
		return &site.Error{Site: siteID, Kind: site.ErrKindRateLimited, HTTPStatus: status, Message: "直播请求触发频率限制 (429)，已停止录制"}
	case http.StatusForbidden:
		return &site.Error{Site: siteID, Kind: site.ErrKindForbidden, HTTPStatus: status, Message: "直播流地址已过期或被拒绝 (403)"}
	case http.StatusNotFound, http.StatusGone:
		return &site.Error{Site: siteID, Kind: site.ErrKindUnavailable, HTTPStatus: status, Message: fmt.Sprintf("直播流节点不可用 (%d)", status)}
	default:
		return &site.Error{Site: siteID, Kind: site.ErrKindNetwork, HTTPStatus: status, Message: fmt.Sprintf("直播流 HTTP 状态异常 (%d)", status)}
	}
}

func checkLiveFLVContentType(siteID site.ID, rawCT string) error {
	if rawCT == "" {
		return nil
	}
	mt, _, err := mime.ParseMediaType(rawCT)
	if err != nil {
		mt = strings.ToLower(strings.TrimSpace(strings.SplitN(rawCT, ";", 2)[0]))
	}
	mt = strings.ToLower(strings.TrimSpace(mt))
	switch mt {
	case "text/html", "application/xhtml+xml", "application/json", "text/json", "text/plain", "application/vnd.apple.mpegurl", "application/x-mpegurl":
		return &site.Error{
			Site:    siteID,
			Kind:    site.ErrKindSchemaChanged,
			Message: fmt.Sprintf("直播流返回了非 FLV 响应类型 (%s)", mt),
		}
	}
	return nil
}
