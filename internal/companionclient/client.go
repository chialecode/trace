package companionclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/companionapi"
)

const (
	connectRaceStaggerDelay = 250 * time.Millisecond
	connectRaceMaxParallel  = 6
	maxReadOnlyRetries      = 2
)

var fetchReadBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64<<10)
		return &b
	},
}

type inFlightFetch struct {
	waiters      int
	totalWaiters int
	cancel       context.CancelFunc
	done         chan struct{}
	data         []byte
	err          error
}

// Client talks to one paired desktop TRACE over pinned-fingerprint TLS 1.3.
type Client struct {
	mu           sync.RWMutex
	record       PairingRecord
	token        string
	appVersion   string
	channel      string
	activeAddr   string
	httpClient   *http.Client
	pollClient   *http.Client
	longClient   *http.Client
	streamClient *http.Client

	inflightMu sync.Mutex
	inflight   map[string]*inFlightFetch

	stats TransferStats
}

// NewClient creates a pinned-TLS companion client for an existing pairing record and token.
// API, poll, and long-operation clients share one pooled keep-alive transport and
// TLS 1.3 session cache, while streaming video uses an isolated high-buffer transport
// sharing the same pinned TLS session cache.
func NewClient(rec PairingRecord, token, appVersion, channel string) (*Client, error) {
	tlsCfg, err := PinnedTLSConfig(rec.FP)
	if err != nil {
		return nil, err
	}
	sharedTr := newPinnedTransportFromTLS(tlsCfg, 0, false)
	streamTr := newPinnedTransportFromTLS(tlsCfg, 15*time.Second, true)
	noRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	rec.Channel = NormalizeChannel(rec.Channel)
	return &Client{
		record:     rec,
		token:      token,
		appVersion: appVersion,
		channel:    NormalizeChannel(channel),
		activeAddr: rec.LastAddr,
		httpClient: &http.Client{
			Transport:     sharedTr,
			Timeout:       15 * time.Second,
			CheckRedirect: noRedirect,
		},
		pollClient: &http.Client{
			Transport:     sharedTr,
			Timeout:       70 * time.Second,
			CheckRedirect: noRedirect,
		},
		longClient: &http.Client{
			Transport:     sharedTr,
			Timeout:       180 * time.Second,
			CheckRedirect: noRedirect,
		},
		streamClient: &http.Client{
			Transport:     streamTr,
			Timeout:       0,
			CheckRedirect: noRedirect,
		},
		inflight: make(map[string]*inFlightFetch),
	}, nil
}

// ActiveAddr returns the currently working "host:port" address.
func (c *Client) ActiveAddr() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.activeAddr != "" {
		return c.activeAddr
	}
	addrs := c.record.OrderedAddrs()
	if len(addrs) > 0 {
		return addrs[0]
	}
	return ""
}

// ActiveBaseURL returns "https://<ActiveAddr>".
func (c *Client) ActiveBaseURL() string {
	addr := c.ActiveAddr()
	if addr == "" {
		return ""
	}
	return "https://" + addr
}

// Token returns the device token (never log this).
func (c *Client) Token() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.token
}

// AppVersion returns the phone app version.
func (c *Client) AppVersion() string { return c.appVersion }

// Channel returns the normalized phone channel ("stable").
func (c *Client) Channel() string { return c.channel }

// HTTPClient returns the pinned HTTP client.
func (c *Client) HTTPClient() *http.Client { return c.httpClient }

// StreamHTTPClient returns the pinned high-buffer HTTP client dedicated to media streaming.
func (c *Client) StreamHTTPClient() *http.Client {
	if c.streamClient != nil {
		return c.streamClient
	}
	return c.httpClient
}

// TransferSnapshot returns current session transfer throughput and reliability metrics.
func (c *Client) TransferSnapshot() TransferSnapshot {
	return c.stats.Snapshot()
}

// Close closes idle connections and cancels any in-flight coalesced media fetches.
func (c *Client) Close() {
	c.inflightMu.Lock()
	var cancels []context.CancelFunc
	for k, call := range c.inflight {
		if call.cancel != nil {
			cancels = append(cancels, call.cancel)
		}
		delete(c.inflight, k)
	}
	c.inflightMu.Unlock()
	for _, fn := range cancels {
		fn()
	}

	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	if c.pollClient != nil {
		c.pollClient.CloseIdleConnections()
	}
	if c.longClient != nil {
		c.longClient.CloseIdleConnections()
	}
	if c.streamClient != nil {
		c.streamClient.CloseIdleConnections()
	}
	c.stats.Reset()
}

// Record returns a copy of the pairing record currently held by this client.
func (c *Client) Record() PairingRecord {
	c.mu.RLock()
	defer c.mu.RUnlock()
	cp := c.record
	cp.Addrs = append([]string(nil), c.record.Addrs...)
	return cp
}

// UpdateAddrs merges newly discovered LAN/VPN "host:port" addresses (e.g. from mDNS)
// ahead of existing addresses without altering the pinned certificate fingerprint.
func (c *Client) UpdateAddrs(addrs []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := make(map[string]bool, len(addrs)+len(c.record.Addrs))
	merged := make([]string, 0, len(addrs)+len(c.record.Addrs))
	add := func(raw string) {
		a := strings.TrimSpace(raw)
		if a == "" || seen[a] {
			return
		}
		seen[a] = true
		merged = append(merged, a)
	}
	for _, a := range addrs {
		add(a)
	}
	for _, a := range c.record.Addrs {
		add(a)
	}
	if len(merged) > 0 {
		c.record.Addrs = merged
		if c.activeAddr == "" {
			c.activeAddr = merged[0]
		}
	}
}

func isFatalConnectErrorKind(k ErrorKind) bool {
	switch k {
	case KindCertChanged, KindUnauthorized, KindProtocolMismatch, KindRateLimited, KindForbiddenSource, KindCanceled:
		return true
	default:
		return false
	}
}

// ConnectStatus tries candidate addresses in the pairing record using staggered
// concurrent racing (LastAddr first, then remaining addresses concurrently after
// a brief stagger or immediate fast-fail) and fetches GET /api/v1/status.
// If status.LoggedIn is false, it returns *Error{Kind: KindDesktopLoggedOut}
// alongside the fetched status (design §8).
func (c *Client) ConnectStatus(ctx context.Context) (companionapi.StatusResponse, string, error) {
	c.mu.RLock()
	addrs := c.record.OrderedAddrs()
	c.mu.RUnlock()
	if len(addrs) == 0 {
		return companionapi.StatusResponse{}, "", &Error{Kind: KindUnreachable}
	}
	if len(addrs) == 1 {
		return c.connectSingleAddr(ctx, addrs[0])
	}

	type probeResult struct {
		idx  int
		addr string
		st   companionapi.StatusResponse
		err  error
	}

	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	resCh := make(chan probeResult, len(addrs))
	sem := make(chan struct{}, connectRaceMaxParallel)
	launch := func(idx int, addr string) {
		go func() {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-raceCtx.Done():
				resCh <- probeResult{idx: idx, addr: addr, err: &Error{Kind: KindCanceled, Cause: raceCtx.Err()}}
				return
			}
			var st companionapi.StatusResponse
			err := c.doOneAddr(raceCtx, c.httpClient, addr, http.MethodGet, companionapi.PathStatus, nil, nil, &st, true, false)
			resCh <- probeResult{idx: idx, addr: addr, st: st, err: err}
		}()
	}

	// Prioritize LastAddr (addrs[0]) first to preserve locality when healthy.
	launch(0, addrs[0])
	launched := 1
	remainingLaunched := false
	launchRemaining := func() {
		if remainingLaunched {
			return
		}
		remainingLaunched = true
		for i := 1; i < len(addrs); i++ {
			launch(i, addrs[i])
			launched++
		}
	}

	stagger := time.NewTimer(connectRaceStaggerDelay)
	defer stagger.Stop()

	var firstErr error
	var refusedErr error
	completed := 0

	for {
		var staggerCh <-chan time.Time
		if !remainingLaunched {
			staggerCh = stagger.C
		}
		select {
		case <-ctx.Done():
			return companionapi.StatusResponse{}, "", &Error{Kind: KindCanceled, Cause: ctx.Err()}
		case <-staggerCh:
			launchRemaining()
		case res := <-resCh:
			completed++
			if res.err == nil {
				cancel()
				c.mu.Lock()
				c.activeAddr = res.addr
				c.record.LastAddr = res.addr
				c.mu.Unlock()
				if !res.st.LoggedIn {
					return res.st, res.addr, &Error{Kind: KindDesktopLoggedOut}
				}
				return res.st, res.addr, nil
			}
			kind := KindOf(res.err)
			if isFatalConnectErrorKind(kind) && ctx.Err() == nil {
				cancel()
				return companionapi.StatusResponse{}, "", res.err
			}
			if firstErr == nil {
				firstErr = res.err
			}
			if kind == KindConnRefused && refusedErr == nil {
				refusedErr = res.err
			}
			if !remainingLaunched {
				stagger.Stop()
				launchRemaining()
			}
			if remainingLaunched && completed >= launched {
				if refusedErr != nil {
					return companionapi.StatusResponse{}, "", refusedErr
				}
				if firstErr == nil {
					firstErr = &Error{Kind: KindUnreachable}
				}
				return companionapi.StatusResponse{}, "", firstErr
			}
		}
	}
}

func (c *Client) connectSingleAddr(ctx context.Context, addr string) (companionapi.StatusResponse, string, error) {
	var st companionapi.StatusResponse
	err := c.doOneAddr(ctx, c.httpClient, addr, http.MethodGet, companionapi.PathStatus, nil, nil, &st, true, false)
	if err != nil {
		return companionapi.StatusResponse{}, "", err
	}
	c.mu.Lock()
	c.activeAddr = addr
	c.record.LastAddr = addr
	c.mu.Unlock()
	if !st.LoggedIn {
		return st, addr, &Error{Kind: KindDesktopLoggedOut}
	}
	return st, addr, nil
}

// Status fetches GET /api/v1/status from the active address (or tries all addresses).
func (c *Client) Status(ctx context.Context) (companionapi.StatusResponse, error) {
	st, _, err := c.ConnectStatus(ctx)
	return st, err
}

// Unpair calls DELETE /api/v1/devices/self to remove this device on the desktop.
func (c *Client) Unpair(ctx context.Context) error {
	addr := c.ActiveAddr()
	if addr == "" {
		return nil
	}
	return c.doOneAddr(ctx, c.httpClient, addr, http.MethodDelete, companionapi.PathDevicesSelf, nil, nil, nil, true, false)
}

// DoJSON sends an authenticated JSON request to path (e.g. "/api/v1/feed") on the active address.
// Idempotent GET requests automatically retry transient transport drops (EOF / connection reset).
func (c *Client) DoJSON(ctx context.Context, method, path string, reqBody any, respOut any) error {
	addr := c.ActiveAddr()
	if addr == "" {
		return &Error{Kind: KindUnreachable}
	}
	var raw []byte
	if reqBody != nil {
		var err error
		raw, err = json.Marshal(reqBody)
		if err != nil {
			return err
		}
	}
	allowRetry := method == http.MethodGet || method == http.MethodHead
	return c.doOneAddr(ctx, c.httpClient, addr, method, path, nil, raw, respOut, true, allowRetry)
}

// FetchBytes downloads raw bytes (e.g. thumbnail or image) over pinned TLS with Bearer auth.
// Concurrent requests for the same path are coalesced via context-aware singleflight
// and automatically retry transient transport drops.
func (c *Client) FetchBytes(ctx context.Context, path string) ([]byte, error) {
	return c.fetchBytesWithLimit(ctx, path, 32<<20, "image")
}

// FetchDanmaku downloads a cached danmaku XML file via the desktop MediaPath whitelist.
func (c *Client) FetchDanmaku(ctx context.Context, itemKey, relPath string) ([]byte, error) {
	if strings.TrimSpace(itemKey) == "" || strings.TrimSpace(relPath) == "" {
		return nil, &Error{Kind: KindServerError, Message: "缺少弹幕路径"}
	}
	return c.fetchBytesWithLimit(ctx, companionapi.MediaPath(itemKey, relPath), 16<<20, "danmaku")
}

// FetchSubtitle downloads a cached subtitle track (WebVTT/SRT) via the desktop MediaPath whitelist.
func (c *Client) FetchSubtitle(ctx context.Context, itemKey, relPath string) ([]byte, error) {
	if strings.TrimSpace(itemKey) == "" || strings.TrimSpace(relPath) == "" {
		return nil, &Error{Kind: KindServerError, Message: "缺少字幕路径"}
	}
	return c.fetchBytesWithLimit(ctx, companionapi.MediaPath(itemKey, relPath), 4<<20, "subtitle")
}

func (c *Client) fetchBytesWithLimit(ctx context.Context, path string, maxBytes int64, resource string) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, &Error{Kind: KindCanceled, Cause: ctx.Err()}
	}
	addr := c.ActiveAddr()
	if addr == "" {
		return nil, &Error{Kind: KindUnreachable}
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	sfKey := addr + "|" + path + "|" + strconv.FormatInt(maxBytes, 10)
	c.inflightMu.Lock()
	if c.inflight == nil {
		c.inflight = make(map[string]*inFlightFetch)
	}
	call, joined := c.inflight[sfKey]
	if joined {
		call.waiters++
		call.totalWaiters++
		c.inflightMu.Unlock()
		c.stats.recordCoalesced()
	} else {
		timeout := 20 * time.Second
		if dl, ok := ctx.Deadline(); ok {
			if rem := time.Until(dl); rem > timeout && rem <= 60*time.Second {
				timeout = rem
			}
		}
		upCtx, upCancel := context.WithTimeout(context.Background(), timeout)
		call = &inFlightFetch{
			waiters:      1,
			totalWaiters: 1,
			cancel:       upCancel,
			done:         make(chan struct{}),
		}
		c.inflight[sfKey] = call
		c.inflightMu.Unlock()

		go func() {
			defer upCancel()
			data, err := c.fetchBytesWithRetry(upCtx, addr, path, maxBytes, resource)
			call.data = data
			call.err = err
			c.inflightMu.Lock()
			if c.inflight[sfKey] == call {
				delete(c.inflight, sfKey)
			}
			c.inflightMu.Unlock()
			close(call.done)
		}()
	}

	select {
	case <-call.done:
		c.inflightMu.Lock()
		shared := call.totalWaiters > 1
		c.inflightMu.Unlock()
		if call.err != nil {
			return nil, call.err
		}
		if shared && len(call.data) > 0 {
			cp := make([]byte, len(call.data))
			copy(cp, call.data)
			return cp, nil
		}
		return call.data, nil
	case <-ctx.Done():
		c.inflightMu.Lock()
		call.waiters--
		var cancelFn context.CancelFunc
		if call.waiters <= 0 {
			if c.inflight[sfKey] == call {
				delete(c.inflight, sfKey)
			}
			cancelFn = call.cancel
		}
		c.inflightMu.Unlock()
		if cancelFn != nil {
			cancelFn()
		}
		return nil, ClassifyTransportError(ctx.Err())
	}
}

func (c *Client) fetchBytesWithRetry(ctx context.Context, addr, path string, maxBytes int64, resource string) (data []byte, result error) {
	event := companionapi.MobileLogEvent{Area: "image", Resource: resource}
	category := transferCatImage
	if resource != "image" {
		event.Area = "media"
		category = transferCatMedia
	} else if strings.HasPrefix(path, companionapi.PathAvatarPrefix) {
		event.Resource = "avatar"
	} else if strings.Contains(path, "?w=") {
		event.Resource = "thumbnail"
	}
	defer func() { c.stats.logTransferFailure(ctx, event, result) }()
	start := c.stats.begin()
	var finalBytes int64
	defer func() {
		c.stats.end(start, category, finalBytes)
	}()

	var lastErr error
	for attempt := 0; attempt <= maxReadOnlyRetries; attempt++ {
		if attempt > 0 {
			c.stats.recordRetry()
			if err := sleepWithContext(ctx, retryBackoff(attempt)); err != nil {
				return nil, ClassifyTransportError(err)
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+addr+path, nil)
		if err != nil {
			return nil, ClassifyTransportError(err)
		}
		c.setCommonHeaders(req, true)
		resp, err := c.httpClient.Do(req)
		if err != nil {
			if ctx.Err() == nil && attempt < maxReadOnlyRetries && isRetryableTransportError(err) {
				lastErr = err
				continue
			}
			return nil, ClassifyTransportError(err)
		}

		raw, readErr := readBoundedBody(resp, maxBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			if ctx.Err() == nil && attempt < maxReadOnlyRetries && isRetryableTransportError(readErr) {
				lastErr = readErr
				continue
			}
			event.Stage = "read"
			event.Status = resp.StatusCode
			return nil, ClassifyTransportError(readErr)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			event.Stage = mediaFailureStage(resp.Header)
			return nil, classifyHTTPStatus(resp.StatusCode, resp.Header, raw, c.appVersion)
		}
		finalBytes = int64(len(raw))
		return raw, nil
	}
	return nil, ClassifyTransportError(lastErr)
}

// ParseAndCache asks the desktop to recognize a shared link/text and enqueue its cache task (FR-MOB-030).
func (c *Client) ParseAndCache(ctx context.Context, input string) (companionapi.ParseAndCacheResponse, error) {
	addr := c.ActiveAddr()
	if addr == "" {
		return companionapi.ParseAndCacheResponse{}, &Error{Kind: KindUnreachable}
	}
	raw, err := json.Marshal(companionapi.ParseAndCacheRequest{Input: input})
	if err != nil {
		return companionapi.ParseAndCacheResponse{}, err
	}
	var out companionapi.ParseAndCacheResponse
	httpCli := c.pollClient
	if httpCli == nil {
		httpCli = c.httpClient
	}
	if err := c.doOneAddr(ctx, httpCli, addr, http.MethodPost, companionapi.PathParseAndCache, nil, raw, &out, true, false); err != nil {
		return companionapi.ParseAndCacheResponse{}, err
	}
	return out, nil
}

// UpdateSubscriptionTags updates capability tags or tracking preset on subscription id (FR-MOB-030).
func (c *Client) UpdateSubscriptionTags(ctx context.Context, id string, req companionapi.UpdateSubscriptionTagsRequest) (companionapi.SubscriptionDetailResponse, error) {
	var out companionapi.SubscriptionDetailResponse
	if err := c.DoJSON(ctx, http.MethodPut, companionapi.SubscriptionTagsPath(id), req, &out); err != nil {
		return companionapi.SubscriptionDetailResponse{}, err
	}
	return out, nil
}

// ResolveConflict resolves a desktop cache conflict with choice ("keep_both", "keep_local", or "use_remote").
func (c *Client) ResolveConflict(ctx context.Context, id, choice string) (companionapi.ResolveConflictResponse, error) {
	addr := c.ActiveAddr()
	if addr == "" {
		return companionapi.ResolveConflictResponse{}, &Error{Kind: KindUnreachable}
	}
	raw, err := json.Marshal(companionapi.ResolveConflictRequest{Choice: choice})
	if err != nil {
		return companionapi.ResolveConflictResponse{}, err
	}
	var out companionapi.ResolveConflictResponse
	httpCli := c.longClient
	if httpCli == nil {
		httpCli = c.pollClient
	}
	if httpCli == nil {
		httpCli = c.httpClient
	}
	if err := c.doOneAddr(ctx, httpCli, addr, http.MethodPost, companionapi.ConflictResolvePath(id), nil, raw, &out, true, false); err != nil {
		return companionapi.ResolveConflictResponse{}, err
	}
	return out, nil
}

// DialEvents opens the WebSocket event stream on the currently active address.
func (c *Client) DialEvents(ctx context.Context, heartbeatTimeout time.Duration) (*EventConn, error) {
	base := c.ActiveBaseURL()
	if base == "" {
		return nil, &Error{Kind: KindUnreachable}
	}
	return DialEvents(ctx, c.httpClient, base, c.Token(), c.appVersion, c.channel, heartbeatTimeout)
}

// RescanUpdateAddrs calls POST /api/v1/pair WITH the device's existing Bearer
// token when an already-paired phone scans a QR code for the same node and
// certificate fingerprint (design §4.7).
func RescanUpdateAddrs(
	ctx context.Context,
	addrs []string,
	fp, existingToken string,
	req companionapi.PairRequest,
) (freshAddrs []string, winningAddr string, err error) {
	if len(addrs) == 0 || existingToken == "" {
		return nil, "", &Error{Kind: KindUnreachable}
	}
	httpCli, err := PinnedHTTPClient(fp, 15*time.Second)
	if err != nil {
		return nil, "", err
	}
	defer httpCli.CloseIdleConnections()

	if req.PairSecret == "" {
		sec, err := RandomHex128()
		if err != nil {
			return nil, "", err
		}
		req.PairSecret = sec
	}
	req.Channel = NormalizeChannel(req.Channel)

	tmp := &Client{
		token:      existingToken,
		appVersion: req.AppVersion,
		channel:    req.Channel,
		httpClient: httpCli,
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, "", err
	}
	var lastErr error
	for _, addr := range addrs {
		var resp companionapi.PairStartResponse
		err := tmp.doOneAddr(ctx, httpCli, addr, http.MethodPost, companionapi.PathPair, nil, body, &resp, true, false)
		if err == nil && !strings.EqualFold(strings.TrimSpace(resp.Status), companionapi.PairStatusUpdated) {
			// The desktop did not accept the existing token as an address refresh.
			// Never treat that as success: the stale token would immediately 401.
			// Current desktops answer a stale token with 401 before consuming the
			// code, so the caller's full-pair fallback reuses the same QR code; an
			// older desktop that already consumed the code here needs a fresh QR.
			return nil, "", &Error{Kind: KindUnauthorized, Code: companionapi.CodeUnauthorized, Message: "电脑端未确认本机令牌"}
		}
		if err == nil {
			port := companionapi.DefaultStablePort
			if _, portStr, splitErr := net.SplitHostPort(addr); splitErr == nil {
				if p, parseErr := strconv.Atoi(portStr); parseErr == nil && p > 0 && p <= 65535 {
					port = p
				}
			}
			out := normalizeEndpointList(resp.Addrs, port)
			if len(out) == 0 {
				out = normalizeEndpointList(addrs, port)
			}
			return out, addr, nil
		}
		lastErr = err
		switch KindOf(err) {
		case KindCertChanged, KindUnauthorized, KindChannelMismatch, KindBadPairingCode, KindProtocolMismatch, KindRateLimited, KindForbiddenSource, KindCanceled:
			return nil, "", err
		}
	}
	if lastErr == nil {
		lastErr = &Error{Kind: KindUnreachable}
	}
	return nil, "", lastErr
}

// PairWithAddrs executes the full pairing handshake (POST /api/v1/pair + long-poll
// GET /api/v1/pair/{pairId}) against candidate addrs with a pinned fingerprint fp.
func PairWithAddrs(
	ctx context.Context,
	addrs []string,
	fp string,
	req companionapi.PairRequest,
	onWaiting func(addr string),
) (token string, winningAddr string, pollMeta companionapi.PairPollResponse, err error) {
	if len(addrs) == 0 {
		return "", "", companionapi.PairPollResponse{}, &Error{Kind: KindUnreachable}
	}
	httpCli, err := PinnedHTTPClient(fp, 15*time.Second)
	if err != nil {
		return "", "", companionapi.PairPollResponse{}, err
	}
	defer httpCli.CloseIdleConnections()
	pollCli, err := PinnedHTTPClient(fp, 70*time.Second)
	if err != nil {
		return "", "", companionapi.PairPollResponse{}, err
	}
	defer pollCli.CloseIdleConnections()

	if req.PairSecret == "" {
		sec, err := RandomHex128()
		if err != nil {
			return "", "", companionapi.PairPollResponse{}, err
		}
		req.PairSecret = sec
	}
	req.Channel = NormalizeChannel(req.Channel)

	tmp := &Client{
		appVersion: req.AppVersion,
		channel:    req.Channel,
		httpClient: httpCli,
		pollClient: pollCli,
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", "", companionapi.PairPollResponse{}, err
	}

	var startResp companionapi.PairStartResponse
	var chosenAddr string
	var lastErr error
	for _, addr := range addrs {
		err := tmp.doOneAddr(ctx, httpCli, addr, http.MethodPost, companionapi.PathPair, nil, body, &startResp, false, false)
		if err == nil && startResp.PairID != "" {
			chosenAddr = addr
			break
		}
		if err == nil {
			err = &Error{Kind: KindServerError, Message: "电脑端未返回配对编号"}
		}
		lastErr = err
		switch KindOf(err) {
		case KindCertChanged, KindChannelMismatch, KindDeviceLimit, KindBadPairingCode, KindProtocolMismatch, KindRateLimited, KindForbiddenSource, KindCanceled:
			return "", "", companionapi.PairPollResponse{}, err
		}
	}
	if chosenAddr == "" {
		if lastErr == nil {
			lastErr = &Error{Kind: KindUnreachable}
		}
		return "", "", companionapi.PairPollResponse{}, lastErr
	}
	if onWaiting != nil {
		onWaiting(chosenAddr)
	}

	pollPath := companionapi.PairPollPath(startResp.PairID)
	extraHdrs := map[string]string{companionapi.HeaderPairSecret: req.PairSecret}
	deadline := time.Now().Add(130 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", "", companionapi.PairPollResponse{}, &Error{Kind: KindCanceled, Cause: ctx.Err()}
		}
		var pr companionapi.PairPollResponse
		err := tmp.doOneAddr(ctx, pollCli, chosenAddr, http.MethodGet, pollPath, extraHdrs, nil, &pr, false, false)
		if err != nil {
			if ce, ok := err.(*Error); ok && ce.Status == http.StatusNotFound {
				return "", "", companionapi.PairPollResponse{}, &Error{Kind: KindPairExpired}
			}
			return "", "", companionapi.PairPollResponse{}, err
		}
		switch strings.ToLower(strings.TrimSpace(pr.Status)) {
		case companionapi.PairStatusApproved:
			if pr.Token == "" {
				return "", "", companionapi.PairPollResponse{}, &Error{Kind: KindServerError, Message: "电脑端未发放设备令牌"}
			}
			return pr.Token, chosenAddr, pr, nil
		case companionapi.PairStatusRejected:
			return "", "", companionapi.PairPollResponse{}, &Error{Kind: KindPairRejected}
		case companionapi.PairStatusExpired:
			return "", "", companionapi.PairPollResponse{}, &Error{Kind: KindPairExpired}
		case companionapi.PairStatusPending, "":
			continue
		default:
			return "", "", companionapi.PairPollResponse{}, &Error{Kind: KindServerError, Message: fmt.Sprintf("未知配对状态：%s", pr.Status)}
		}
	}
	return "", "", companionapi.PairPollResponse{}, &Error{Kind: KindPairExpired}
}

func (c *Client) setCommonHeaders(req *http.Request, includeAuth bool) {
	if includeAuth && c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set(companionapi.HeaderProtocol, companionapi.ProtocolVersion)
	if c.appVersion != "" {
		req.Header.Set(companionapi.HeaderVersion, c.appVersion)
	}
	if c.channel != "" {
		req.Header.Set(companionapi.HeaderChannel, c.channel)
	}
}

func (c *Client) doOneAddr(
	ctx context.Context,
	httpCli *http.Client,
	addr, method, path string,
	extraHeaders map[string]string,
	reqBody []byte,
	out any,
	includeAuth bool,
	allowRetry bool,
) (result error) {
	if path != companionapi.PathMobileLogs && includeAuth {
		defer func() { c.stats.logFailure(ctx, "api", result) }()
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	maxAttempts := 1
	if allowRetry {
		maxAttempts = 1 + maxReadOnlyRetries
	}

	start := c.stats.begin()
	var finalBytes int64
	defer func() {
		c.stats.end(start, transferCatAPI, finalBytes)
	}()

	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			c.stats.recordRetry()
			if err := sleepWithContext(ctx, retryBackoff(attempt)); err != nil {
				return ClassifyTransportError(err)
			}
		}
		var rd io.Reader
		if reqBody != nil {
			rd = bytes.NewReader(reqBody)
		}
		req, err := http.NewRequestWithContext(ctx, method, "https://"+addr+path, rd)
		if err != nil {
			return ClassifyTransportError(err)
		}
		c.setCommonHeaders(req, includeAuth)
		if reqBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}

		resp, err := httpCli.Do(req)
		if err != nil {
			if allowRetry && ctx.Err() == nil && attempt+1 < maxAttempts && isRetryableTransportError(err) {
				lastErr = err
				continue
			}
			return ClassifyTransportError(err)
		}

		raw, readErr := readBoundedBody(resp, 8<<20)
		_ = resp.Body.Close()
		if readErr != nil {
			if allowRetry && ctx.Err() == nil && attempt+1 < maxAttempts && isRetryableTransportError(readErr) {
				lastErr = readErr
				continue
			}
			return ClassifyTransportError(readErr)
		}
		finalBytes = int64(len(raw))
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out != nil && len(raw) > 0 {
				if err := json.Unmarshal(raw, out); err != nil {
					return &Error{Kind: KindServerError, Status: resp.StatusCode, Message: "电脑端响应格式不正确"}
				}
			}
			return nil
		}
		return classifyHTTPStatus(resp.StatusCode, resp.Header, raw, c.appVersion)
	}
	return ClassifyTransportError(lastErr)
}

type writerOnly struct{ io.Writer }

func readBoundedBody(resp *http.Response, maxBytes int64) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, nil
	}
	if resp.Request != nil && resp.Request.Method == http.MethodHead {
		return nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = 8 << 20
	}
	const maxPreAlloc = 1 << 20
	preAlloc := 0
	verifyExact := resp.ContentLength > 0 && resp.ContentLength <= maxBytes &&
		!resp.Uncompressed && resp.Header.Get("Content-Encoding") == ""
	if resp.ContentLength > 0 {
		capHint := resp.ContentLength
		if capHint > maxBytes {
			capHint = maxBytes
		}
		if capHint > maxPreAlloc {
			capHint = maxPreAlloc
		}
		preAlloc = int(capHint)
	}

	buf := bytes.NewBuffer(make([]byte, 0, preAlloc))
	copyBufPtr := fetchReadBufPool.Get().(*[]byte)
	defer fetchReadBufPool.Put(copyBufPtr)

	// Wrap buf in writerOnly so io.CopyBuffer uses the pooled 64 KiB buffer
	// rather than falling back to bytes.Buffer.ReadFrom.
	n, err := io.CopyBuffer(writerOnly{buf}, io.LimitReader(resp.Body, maxBytes), *copyBufPtr)
	if err != nil {
		return nil, err
	}
	if verifyExact && n < resp.ContentLength {
		return nil, io.ErrUnexpectedEOF
	}
	return buf.Bytes(), nil
}

func isRetryableTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, errFingerprintMismatch) {
		return false
	}
	if ce := (*Error)(nil); errors.As(err, &ce) && ce != nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	lower := strings.ToLower(err.Error())
	if isConnRefused(err, lower) {
		return false
	}
	if strings.Contains(lower, errFingerprintMismatch.Error()) ||
		strings.Contains(lower, "tls:") ||
		strings.Contains(lower, "x509:") {
		return false
	}
	if strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "forcibly closed") ||
		strings.Contains(lower, "broken pipe") ||
		strings.Contains(lower, "server closed idle connection") ||
		strings.Contains(lower, "use of closed network connection") ||
		strings.Contains(lower, "unexpected eof") ||
		strings.Contains(lower, "wsarecv:") ||
		strings.Contains(lower, "wsasend:") {
		return true
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return true
	}
	return false
}

func retryBackoff(attempt int) time.Duration {
	switch attempt {
	case 1:
		return 60 * time.Millisecond
	case 2:
		return 180 * time.Millisecond
	default:
		return 350 * time.Millisecond
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
