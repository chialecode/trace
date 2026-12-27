package companionclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/companionapi"
)

const (
	ticketKindMedia          = "media"
	ticketKindLivePreview    = "live_preview"
	ticketKindLivePreviewHLS = "live_preview_hls"

	proxyCopyBufferBytes     = 256 << 10
	maxProxyPreHeaderRetries = 2
	maxProxyMidStreamResumes = 3
)

var proxyCopyBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, proxyCopyBufferBytes)
		return &b
	},
}

type mediaTicket struct {
	ticket       string
	kind         string
	key          string
	relPath      string
	recordingKey string
}

// MediaProxy is a loopback-only HTTP server (127.0.0.1:<random port>) that
// forwards system video player requests over pinned-fingerprint TLS + Bearer
// token to the desktop companion server (design §6, FR-MOB-030).
// It uses a dedicated high-buffer streaming transport pool, 256 KiB pooled copy
// buffers, and automatic mid-stream Range resume on transient LAN/Wi-Fi jitter.
type MediaProxy struct {
	mu           sync.Mutex
	srv          *http.Server
	ln           net.Listener
	addr         string
	client       *http.Client
	streamClient *http.Client
	ownedStream  *http.Transport
	target       func() (baseURL, token, version, channel string, ok bool)
	tickets      map[string]mediaTicket
	nextReqID    uint64
	active       map[string]map[uint64]context.CancelFunc
	stats        TransferStats
}

// NewMediaProxy starts an idle loopback HTTP proxy on 127.0.0.1:0.
// target provides the active desktop baseURL ("https://host:port"), bearer token,
// client version, and channel. httpClient should be a pinned-fingerprint client.
func NewMediaProxy(httpClient *http.Client, target func() (baseURL, token, version, channel string, ok bool)) (*MediaProxy, error) {
	if httpClient == nil || target == nil {
		return nil, errors.New("companionclient: media proxy requires httpClient and target")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	streamCli := *httpClient
	streamCli.Timeout = 0
	var ownedTr *http.Transport
	if origTr, ok := httpClient.Transport.(*http.Transport); ok && origTr != nil {
		tr := origTr.Clone()
		tr.ReadBufferSize = proxyCopyBufferBytes
		tr.WriteBufferSize = proxyCopyBufferBytes
		tr.MaxIdleConns = 16
		tr.MaxIdleConnsPerHost = 8
		tr.IdleConnTimeout = 45 * time.Second
		tr.DisableCompression = true
		if tr.ResponseHeaderTimeout == 0 || tr.ResponseHeaderTimeout > 20*time.Second {
			tr.ResponseHeaderTimeout = 15 * time.Second
		}
		tr.ForceAttemptHTTP2 = false
		streamCli.Transport = tr
		ownedTr = tr
	}

	p := &MediaProxy{
		ln:           ln,
		addr:         ln.Addr().String(),
		client:       httpClient,
		streamClient: &streamCli,
		ownedStream:  ownedTr,
		target:       target,
		tickets:      make(map[string]mediaTicket),
		active:       make(map[string]map[uint64]context.CancelFunc),
	}
	p.srv = &http.Server{
		Handler:           http.HandlerFunc(p.serveHTTP),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		_ = p.srv.Serve(ln)
	}()
	return p, nil
}

// TransferSnapshot returns streaming throughput, retry, and Range-resume metrics.
func (p *MediaProxy) TransferSnapshot() TransferSnapshot {
	return p.stats.Snapshot()
}

// IssueTicket mints a 128-bit random in-memory ticket bound to a single (key, relPath)
// and returns the loopback URL and ticket string.
func (p *MediaProxy) IssueTicket(key, relPath string) (loopbackURL string, ticket string, err error) {
	key = strings.TrimSpace(key)
	relPath = strings.TrimPrefix(strings.TrimSpace(relPath), "/")
	if key == "" || relPath == "" {
		return "", "", errors.New("companionclient: media key and relPath are required")
	}
	t, err := RandomBase64URL128()
	if err != nil {
		return "", "", err
	}
	p.mu.Lock()
	if p.tickets == nil {
		p.mu.Unlock()
		return "", "", errors.New("companionclient: media proxy is closed")
	}
	p.tickets[t] = mediaTicket{ticket: t, kind: ticketKindMedia, key: key, relPath: relPath}
	addr := p.addr
	p.mu.Unlock()

	escapedPath := escapeMediaPath(key, relPath)
	return fmt.Sprintf("http://%s/media/%s?t=%s", addr, escapedPath, url.QueryEscape(t)), t, nil
}

// IssueLivePreviewTicket mints a 128-bit random in-memory ticket bound to one active
// live recording's .part preview endpoint (/api/v1/live/recordings/{id}/preview).
func (p *MediaProxy) IssueLivePreviewTicket(recordingKey string) (loopbackURL string, ticket string, err error) {
	recKey := strings.TrimSpace(recordingKey)
	if recKey == "" {
		return "", "", errors.New("companionclient: recordingKey is required")
	}
	t, err := RandomBase64URL128()
	if err != nil {
		return "", "", err
	}
	p.mu.Lock()
	if p.tickets == nil {
		p.mu.Unlock()
		return "", "", errors.New("companionclient: media proxy is closed")
	}
	p.tickets[t] = mediaTicket{ticket: t, kind: ticketKindLivePreview, recordingKey: recKey}
	addr := p.addr
	p.mu.Unlock()

	return fmt.Sprintf("http://%s/live-preview/%s/preview?t=%s", addr, url.PathEscape(recKey), url.QueryEscape(t)), t, nil
}

// IssueLivePreviewHLSTicket mints a 128-bit random in-memory ticket bound to one active
// live recording's HLS preview playlist (/api/v1/live/recordings/{id}/preview.m3u8) and
// its corresponding byte-range preview segments under the same ticket.
func (p *MediaProxy) IssueLivePreviewHLSTicket(recordingKey string) (playlistURL string, ticket string, err error) {
	recKey := strings.TrimSpace(recordingKey)
	if recKey == "" {
		return "", "", errors.New("companionclient: recordingKey is required")
	}
	t, err := RandomBase64URL128()
	if err != nil {
		return "", "", err
	}
	p.mu.Lock()
	if p.tickets == nil {
		p.mu.Unlock()
		return "", "", errors.New("companionclient: media proxy is closed")
	}
	p.tickets[t] = mediaTicket{ticket: t, kind: ticketKindLivePreviewHLS, recordingKey: recKey}
	addr := p.addr
	p.mu.Unlock()

	return fmt.Sprintf("http://%s/live-preview/%s/preview.m3u8?t=%s", addr, url.PathEscape(recKey), url.QueryEscape(t)), t, nil
}

// RevokeTicket invalidates a previously issued ticket and cancels any in-flight
// upstream requests using that ticket immediately.
func (p *MediaProxy) RevokeTicket(ticket string) {
	if ticket == "" {
		return
	}
	var cancels []context.CancelFunc
	p.mu.Lock()
	delete(p.tickets, ticket)
	if reqs := p.active[ticket]; reqs != nil {
		for _, fn := range reqs {
			cancels = append(cancels, fn)
		}
		delete(p.active, ticket)
	}
	p.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

// RevokeAll invalidates every active playback ticket and cancels all in-flight
// upstream streams immediately (called on disconnect/background).
func (p *MediaProxy) RevokeAll() {
	var cancels []context.CancelFunc
	p.mu.Lock()
	if p.tickets != nil {
		clear(p.tickets)
	}
	for t, reqs := range p.active {
		for _, fn := range reqs {
			cancels = append(cancels, fn)
		}
		delete(p.active, t)
	}
	p.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

// Close revokes all tickets, cancels active upstream streams, and shuts down the loopback listener.
func (p *MediaProxy) Close() error {
	var cancels []context.CancelFunc
	p.mu.Lock()
	if p.tickets != nil {
		clear(p.tickets)
		p.tickets = nil
	}
	for t, reqs := range p.active {
		for _, fn := range reqs {
			cancels = append(cancels, fn)
		}
		delete(p.active, t)
	}
	srv := p.srv
	ownedTr := p.ownedStream
	p.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
	if ownedTr != nil {
		ownedTr.CloseIdleConnections()
	}
	p.stats.Reset()
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
		return err
	}
	return nil
}

func (p *MediaProxy) registerActive(ticket string, parent context.Context) (context.Context, uint64, func(), bool) {
	ctx, cancel := context.WithCancel(parent)
	p.mu.Lock()
	if _, ok := p.tickets[ticket]; !ok {
		p.mu.Unlock()
		cancel()
		return nil, 0, nil, false
	}
	p.nextReqID++
	reqID := p.nextReqID
	if p.active[ticket] == nil {
		p.active[ticket] = make(map[uint64]context.CancelFunc)
	}
	p.active[ticket][reqID] = cancel
	p.mu.Unlock()

	cleanup := func() {
		p.mu.Lock()
		if reqs := p.active[ticket]; reqs != nil {
			delete(reqs, reqID)
			if len(reqs) == 0 {
				delete(p.active, ticket)
			}
		}
		p.mu.Unlock()
		cancel()
	}
	return ctx, reqID, cleanup, true
}

func (p *MediaProxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ticket := r.URL.Query().Get("t")
	if ticket == "" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	p.mu.Lock()
	mt, ok := p.tickets[ticket]
	p.mu.Unlock()
	if !ok {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	var upstreamPath string
	rewriteHLS := false

	switch mt.kind {
	case ticketKindMedia, "":
		expectedPath := "/media/" + escapeMediaPath(mt.key, mt.relPath)
		if r.URL.EscapedPath() != expectedPath && r.URL.Path != "/media/"+mt.key+"/"+mt.relPath {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		upstreamPath = companionapi.MediaPath(mt.key, mt.relPath)

	case ticketKindLivePreview:
		expectedEsc := "/live-preview/" + url.PathEscape(mt.recordingKey) + "/preview"
		expectedRaw := "/live-preview/" + mt.recordingKey + "/preview"
		if r.URL.EscapedPath() != expectedEsc && r.URL.Path != expectedRaw {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		upstreamPath = appendLivePreviewQuery(companionapi.LiveRecordingPreviewPath(mt.recordingKey), r.URL.Query())

	case ticketKindLivePreviewHLS:
		expectedHLSEsc := "/live-preview/" + url.PathEscape(mt.recordingKey) + "/preview.m3u8"
		expectedHLSRaw := "/live-preview/" + mt.recordingKey + "/preview.m3u8"
		expectedSegEsc := "/live-preview/" + url.PathEscape(mt.recordingKey) + "/preview"
		expectedSegRaw := "/live-preview/" + mt.recordingKey + "/preview"
		switch {
		case r.URL.EscapedPath() == expectedHLSEsc || r.URL.Path == expectedHLSRaw:
			upstreamPath = appendLivePreviewQuery(companionapi.LiveRecordingPreviewHLSPath(mt.recordingKey), r.URL.Query())
			rewriteHLS = true
		case r.URL.EscapedPath() == expectedSegEsc || r.URL.Path == expectedSegRaw:
			upstreamPath = appendLivePreviewQuery(companionapi.LiveRecordingPreviewPath(mt.recordingKey), r.URL.Query())
		default:
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

	default:
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	baseURL, token, version, channel, connected := p.target()
	if !connected || baseURL == "" || token == "" {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}

	upCtx, _, cleanup, stillValid := p.registerActive(mt.ticket, r.Context())
	if !stillValid {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	defer cleanup()

	upstreamURL := strings.TrimRight(baseURL, "/") + upstreamPath
	reqRange := r.Header.Get("Range")
	reqIfRange := r.Header.Get("If-Range")

	buildUpstreamReq := func(rangeHdr, ifRangeHdr string) (*http.Request, error) {
		upReq, err := http.NewRequestWithContext(upCtx, r.Method, upstreamURL, nil)
		if err != nil {
			return nil, err
		}
		upReq.Header.Set("Authorization", "Bearer "+token)
		upReq.Header.Set(companionapi.HeaderProtocol, companionapi.ProtocolVersion)
		if version != "" {
			upReq.Header.Set(companionapi.HeaderVersion, version)
		}
		if channel != "" {
			upReq.Header.Set(companionapi.HeaderChannel, channel)
		}
		if rangeHdr != "" {
			upReq.Header.Set("Range", rangeHdr)
		}
		if ifRangeHdr != "" {
			upReq.Header.Set("If-Range", ifRangeHdr)
		}
		return upReq, nil
	}

	reqStart := p.stats.begin()
	var totalForwarded int64
	defer func() {
		p.stats.end(reqStart, transferCatMedia, 0)
	}()

	// Stream response directly over dedicated pooled transport; retry transient
	// pre-header transport drops (e.g. stale idle socket or brief Wi-Fi blip).
	event := companionapi.MobileLogEvent{Area: "media", Resource: "file", Range: reqRange != ""}
	if mt.kind != ticketKindMedia && mt.kind != "" {
		event.Resource = "live"
	}
	resp, err := p.doUpstreamWithRetry(upCtx, event, func() (*http.Request, error) {
		return buildUpstreamReq(reqRange, reqIfRange)
	})
	if err != nil {
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}

	if rewriteHLS && resp.StatusCode == http.StatusOK {
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		p.stats.recordBytes(transferCatMedia, int64(len(raw)), time.Since(reqStart))
		rewritten := rewriteHLSPlaylistTicket(string(raw), mt.ticket)
		for _, hdr := range []string{companionapi.HeaderLivePart, companionapi.HeaderLiveBytes} {
			if v := resp.Header.Get(hdr); v != "" {
				w.Header().Set(hdr, v)
			}
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, rewritten)
		}
		return
	}

	for _, hdr := range []string{
		"Content-Type",
		"Content-Length",
		"Content-Range",
		"Accept-Ranges",
		"ETag",
		"Last-Modified",
		companionapi.HeaderLivePart,
		companionapi.HeaderLiveBytes,
	} {
		if v := resp.Header.Get(hdr); v != "" {
			w.Header().Set(hdr, v)
		}
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		_ = resp.Body.Close()
		return
	}

	isStaticMedia := mt.kind == ticketKindMedia || mt.kind == ""
	flusher, _ := w.(http.Flusher)
	win, resumable := parseResumableWindow(resp)
	if !isStaticMedia {
		resumable = false
	}
	ifRangeVal := strongIfRangeValidator(resp.Header)

	bufPtr := proxyCopyBufPool.Get().(*[]byte)
	defer proxyCopyBufPool.Put(bufPtr)
	buf := *bufPtr

	curResp := resp
	resumes := 0
	for {
		chunkStart := time.Now()
		var chunkBytes int64
		var readErr error
		var writeErr error

		for {
			if upCtx.Err() != nil {
				readErr = upCtx.Err()
				break
			}
			nr, rErr := curResp.Body.Read(buf)
			if nr > 0 {
				if upCtx.Err() != nil {
					readErr = upCtx.Err()
					break
				}
				if resumable && totalForwarded+int64(nr) > win.expectedLen {
					nr = int(win.expectedLen - totalForwarded)
				}
				if nr > 0 {
					nw, wErr := w.Write(buf[:nr])
					if nw > 0 {
						totalForwarded += int64(nw)
						chunkBytes += int64(nw)
						if !isStaticMedia && flusher != nil {
							flusher.Flush()
						}
						if chunkBytes >= proxyCopyBufferBytes {
							p.stats.recordBytes(transferCatMedia, chunkBytes, time.Since(chunkStart))
							chunkBytes = 0
							chunkStart = time.Now()
						}
					}
					if wErr != nil || nw != nr {
						writeErr = wErr
						if writeErr == nil {
							writeErr = io.ErrShortWrite
						}
						break
					}
				}
			}
			if rErr != nil {
				readErr = rErr
				break
			}
		}
		if chunkBytes > 0 {
			p.stats.recordBytes(transferCatMedia, chunkBytes, time.Since(chunkStart))
		}
		_ = curResp.Body.Close()

		// Downstream player disconnected or seeked away: stop immediately without retrying.
		if writeErr != nil {
			return
		}
		// Clean completion.
		if readErr == io.EOF && (!resumable || totalForwarded >= win.expectedLen) {
			return
		}
		// Only attempt mid-stream Range resume for static media with known byte bounds.
		if !resumable || totalForwarded >= win.expectedLen || upCtx.Err() != nil || resumes >= maxProxyMidStreamResumes || (readErr != io.EOF && !isRetryableTransportError(readErr)) {
			if !resumable || totalForwarded < win.expectedLen {
				event.Stage = "read"
				event.Status = curResp.StatusCode
				p.stats.logTransferFailure(upCtx, event, ClassifyTransportError(readErr))
			}
			return
		}

		resumes++
		if err := sleepWithContext(upCtx, proxyResumeBackoff(resumes)); err != nil {
			return
		}

		nextStart := win.start + totalForwarded
		nextRange := fmt.Sprintf("bytes=%d-%d", nextStart, win.end)
		event.Range = true
		event.Stage = "resume"
		resumedResp, rErr := p.doUpstreamWithRetry(upCtx, event, func() (*http.Request, error) {
			return buildUpstreamReq(nextRange, ifRangeVal)
		})
		if rErr != nil {
			return
		}
		if resumedResp.StatusCode != http.StatusPartialContent {
			if resumedResp.StatusCode < 400 {
				p.stats.logTransferFailure(upCtx, event, &Error{Kind: KindServerError, Status: resumedResp.StatusCode})
			}
			_ = resumedResp.Body.Close()
			return
		}
		rWin, ok := parseContentRangeHeader(resumedResp.Header.Get("Content-Range"))
		if !ok || rWin.start != nextStart || (win.total > 0 && rWin.total > 0 && rWin.total != win.total) {
			p.stats.logTransferFailure(upCtx, event, &Error{Kind: KindServerError, Status: resumedResp.StatusCode})
			_ = resumedResp.Body.Close()
			return
		}
		p.stats.recordRangeResume()
		curResp = resumedResp
	}
}

func (p *MediaProxy) doUpstreamWithRetry(ctx context.Context, event companionapi.MobileLogEvent, makeReq func() (*http.Request, error)) (response *http.Response, result error) {
	defer func() {
		if response != nil && response.StatusCode >= 400 {
			if event.Stage == "" {
				event.Stage = mediaFailureStage(response.Header)
			}
			p.stats.logTransferFailure(ctx, event, classifyHTTPStatus(response.StatusCode, response.Header, nil, ""))
			return
		}
		if result != nil {
			p.stats.logTransferFailure(ctx, event, ClassifyTransportError(result))
		}
	}()
	cli := p.streamClient
	if cli == nil {
		c := *p.client
		c.Timeout = 0
		cli = &c
	}
	var lastErr error
	for attempt := 0; attempt <= maxProxyPreHeaderRetries; attempt++ {
		if attempt > 0 {
			p.stats.recordRetry()
			if err := sleepWithContext(ctx, proxyResumeBackoff(attempt)); err != nil {
				return nil, err
			}
		}
		req, err := makeReq()
		if err != nil {
			return nil, err
		}
		resp, err := cli.Do(req)
		if err == nil {
			return resp, nil
		}
		if ctx.Err() != nil || attempt >= maxProxyPreHeaderRetries || !isRetryableTransportError(err) {
			return nil, err
		}
		lastErr = err
	}
	return nil, lastErr
}

type resumableWindow struct {
	start       int64
	end         int64
	total       int64
	expectedLen int64
}

func parseResumableWindow(resp *http.Response) (resumableWindow, bool) {
	if resp == nil {
		return resumableWindow{}, false
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		return parseContentRangeHeader(resp.Header.Get("Content-Range"))
	case http.StatusOK:
		if !strings.EqualFold(strings.TrimSpace(resp.Header.Get("Accept-Ranges")), "bytes") || resp.ContentLength <= 0 {
			return resumableWindow{}, false
		}
		return resumableWindow{
			start:       0,
			end:         resp.ContentLength - 1,
			total:       resp.ContentLength,
			expectedLen: resp.ContentLength,
		}, true
	default:
		return resumableWindow{}, false
	}
}

func parseContentRangeHeader(raw string) (resumableWindow, bool) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "bytes ") {
		return resumableWindow{}, false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(s, "bytes "))
	spanPart, totalPart, ok := strings.Cut(rest, "/")
	if !ok {
		return resumableWindow{}, false
	}
	startStr, endStr, ok := strings.Cut(spanPart, "-")
	if !ok {
		return resumableWindow{}, false
	}
	start, err1 := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	end, err2 := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end < start {
		return resumableWindow{}, false
	}
	var total int64
	totalPart = strings.TrimSpace(totalPart)
	if totalPart != "*" {
		t, err := strconv.ParseInt(totalPart, 10, 64)
		if err != nil || t <= end {
			return resumableWindow{}, false
		}
		total = t
	}
	return resumableWindow{
		start:       start,
		end:         end,
		total:       total,
		expectedLen: end - start + 1,
	}, true
}

// strongIfRangeValidator picks a RFC 9110 §13.1.5 compliant If-Range value
// (strong ETag only, never a weak "W/..." ETag; falling back to Last-Modified).
func strongIfRangeValidator(hdr http.Header) string {
	if etag := strings.TrimSpace(hdr.Get("ETag")); etag != "" && !strings.HasPrefix(etag, "W/") {
		return etag
	}
	return strings.TrimSpace(hdr.Get("Last-Modified"))
}

func proxyResumeBackoff(attempt int) time.Duration {
	switch attempt {
	case 1:
		return 80 * time.Millisecond
	case 2:
		return 220 * time.Millisecond
	default:
		return 450 * time.Millisecond
	}
}

func appendLivePreviewQuery(path string, q url.Values) string {
	out := url.Values{}
	if part := strings.TrimSpace(q.Get("part")); part != "" {
		if n, err := strconv.Atoi(part); err == nil && n > 0 {
			out.Set("part", strconv.Itoa(n))
		}
	}
	if strings.EqualFold(strings.TrimSpace(q.Get("mode")), "stream") {
		out.Set("mode", "stream")
	}
	if len(out) == 0 {
		return path
	}
	return path + "?" + out.Encode()
}

func rewriteHLSPlaylistTicket(playlist, ticket string) string {
	escapedT := url.QueryEscape(ticket)
	lines := strings.Split(playlist, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "#EXT-X-MAP:"):
			lines[i] = rewriteHLSAttrURI(line, escapedT)
		case strings.HasPrefix(trimmed, "preview"):
			lines[i] = appendTicketQueryParam(trimmed, escapedT)
		}
	}
	return strings.Join(lines, "\n")
}

func rewriteHLSAttrURI(line, escapedT string) string {
	const marker = `URI="`
	idx := strings.Index(line, marker)
	if idx < 0 {
		return line
	}
	start := idx + len(marker)
	end := strings.IndexByte(line[start:], '"')
	if end < 0 {
		return line
	}
	origURI := line[start : start+end]
	newURI := appendTicketQueryParam(origURI, escapedT)
	return line[:start] + newURI + line[start+end:]
}

func appendTicketQueryParam(uri, escapedT string) string {
	if strings.Contains(uri, "?") {
		return uri + "&t=" + escapedT
	}
	return uri + "?t=" + escapedT
}

func escapeMediaPath(key, relPath string) string {
	segs := strings.Split(strings.TrimPrefix(relPath, "/"), "/")
	escaped := make([]string, 0, len(segs)+1)
	escaped = append(escaped, url.PathEscape(key))
	for _, s := range segs {
		escaped = append(escaped, url.PathEscape(s))
	}
	return strings.Join(escaped, "/")
}
