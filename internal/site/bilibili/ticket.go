package bilibili

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/site"
)

const (
	webTicketEndpointPath   = "/bapis/bilibili.api.ticket.v1.Ticket/GenWebTicket"
	webTicketKeyID          = "ec02"
	webTicketHMACKey        = "XgwSnGZ1p"
	webTicketDefaultTTLSec  = 3 * 24 * 3600  // 259200s (3 days)
	webTicketMaxTTLSec      = 30 * 24 * 3600 // defensive upper bound against clock/overflow anomalies
	webTicketRefreshMargin  = 6 * time.Hour
	webTicketFailCooldown   = 10 * time.Minute
	webTicketMaxValueLength = 2048
)

// WebTicket holds the parsed session ticket and WBI nav keys returned by GenWebTicket.
type WebTicket struct {
	Ticket    string
	CreatedAt int64
	TTL       int64
	ExpiresAt time.Time
	ImgKey    string
	SubKey    string
}

type webTicketCall struct {
	credHash       string
	autoSource     string
	done           chan struct{}
	err            error
	callerCanceled bool
}

// GenWebTicketHexSign computes Bilibili's ec02 HMAC-SHA256 hex signature over "ts<unixSec>".
func GenWebTicketHexSign(unixSec int64) string {
	mac := hmac.New(sha256.New, []byte(webTicketHMACKey))
	mac.Write([]byte("ts" + strconv.FormatInt(unixSec, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// GenWebTicket calls Bilibili's GenWebTicket endpoint to obtain a 3-day bili_ticket
// and fresh WBI nav keys. When the client has an active credential, the returned
// ticket is cached in memory for outgoing Cookie overlay (without mutating the
// persisted credential store) and WBI keys are opportunistically seeded if stale.
func (c *Client) GenWebTicket(ctx context.Context) (WebTicket, error) {
	credHash := c.currentCredHash()
	c.ticketMu.Lock()
	startGen := c.ticketGen
	c.ticketMu.Unlock()

	wt, err := c.fetchWebTicket(ctx, true)
	if err != nil {
		return WebTicket{}, err
	}
	if credHash != "" {
		c.storeWebTicket(credHash, startGen, wt)
	}
	if wt.ImgKey != "" && wt.SubKey != "" {
		c.seedWBIKeysIfStale(wt.ImgKey, wt.SubKey)
	}
	return wt, nil
}

func (c *Client) fetchWebTicket(ctx context.Context, reportAuto bool) (wt WebTicket, result error) {
	if reportAuto {
		defer func() { c.ReportAutomaticError(ctx, result) }()
	}
	now := c.nowFunc()
	ts := now.Unix()
	includeCookies := c.HasAuth()
	csrf := ""
	if includeCookies && c.credStore != nil {
		csrf = strings.TrimSpace(c.credStore.CSRF())
	}

	q := url.Values{}
	q.Set("key_id", webTicketKeyID)
	q.Set("hexsign", GenWebTicketHexSign(ts))
	q.Set("context[ts]", strconv.FormatInt(ts, 10))
	q.Set("csrf", csrf)

	fullURL := strings.TrimRight(c.endpoints.APIBase, "/") + webTicketEndpointPath + "?" + q.Encode()
	safeEndpoint := site.SanitizeEndpoint(fullURL)

	_, raw, err := c.doAPIRequestWithOptions(ctx, http.MethodPost, fullURL, nil, "", includeCookies, apiRequestOptions{
		referer:       DefaultReferer,
		origin:        DefaultOrigin,
		skipWebTicket: true,
	})
	if err != nil {
		return WebTicket{}, err
	}

	payload, envErr := c.decodeBiliEnvelope(raw, safeEndpoint, includeCookies)
	if envErr != nil {
		return WebTicket{}, envErr
	}
	if len(payload) == 0 || string(payload) == "null" {
		return WebTicket{}, &SiteError{
			Site:     site.Bilibili,
			Kind:     ErrKindSchemaChanged,
			Endpoint: safeEndpoint,
			Message:  "GenWebTicket 响应缺少 data 字段",
		}
	}

	var data struct {
		Ticket    string `json:"ticket"`
		CreatedAt int64  `json:"created_at"`
		TTL       int64  `json:"ttl"`
		Nav       struct {
			Img    string `json:"img"`
			Sub    string `json:"sub"`
			ImgURL string `json:"img_url"`
			SubURL string `json:"sub_url"`
		} `json:"nav"`
	}
	if err := json.Unmarshal(payload, &data); err != nil {
		return WebTicket{}, &SiteError{
			Site:     site.Bilibili,
			Kind:     ErrKindSchemaChanged,
			Endpoint: safeEndpoint,
			Message:  "解析 GenWebTicket 响应失败",
			Err:      err,
		}
	}

	ticket := strings.TrimSpace(data.Ticket)
	if !isSafeWebTicketValue(ticket) {
		return WebTicket{}, &SiteError{
			Site:     site.Bilibili,
			Kind:     ErrKindSchemaChanged,
			Endpoint: safeEndpoint,
			Message:  "GenWebTicket 未返回有效的 ticket 字段",
		}
	}

	createdAt := data.CreatedAt
	if createdAt <= 0 {
		createdAt = ts
	}
	ttl := data.TTL
	if ttl <= 0 {
		ttl = webTicketDefaultTTLSec
	} else if ttl > webTicketMaxTTLSec {
		ttl = webTicketMaxTTLSec
	}
	expiresAt := time.Unix(createdAt+ttl, 0).UTC()

	rawImg := strings.TrimSpace(data.Nav.Img)
	if rawImg == "" {
		rawImg = strings.TrimSpace(data.Nav.ImgURL)
	}
	rawSub := strings.TrimSpace(data.Nav.Sub)
	if rawSub == "" {
		rawSub = strings.TrimSpace(data.Nav.SubURL)
	}
	imgKey := ExtractWBIKey(rawImg)
	subKey := ExtractWBIKey(rawSub)
	if MixinKey(imgKey, subKey) == "" {
		imgKey = ""
		subKey = ""
	}

	return WebTicket{
		Ticket:    ticket,
		CreatedAt: createdAt,
		TTL:       ttl,
		ExpiresAt: expiresAt,
		ImgKey:    imgKey,
		SubKey:    subKey,
	}, nil
}

// ensureWebTicket lazily obtains or refreshes the in-memory bili_ticket via
// single-flight GenWebTicket when missing or within the proactive refresh margin.
//
// Transient/non-risk failures enter a cooldown backoff and fail-open (returning nil)
// so normal API calls continue without stampeding GenWebTicket. Risk/auth/rate-limit
// and cancellation errors stop immediately and propagate to the caller without retry.
func (c *Client) ensureWebTicket(ctx context.Context) error {
	if c == nil || !c.autoRefreshWebTicket || c.credStore == nil || !c.credStore.HasActiveCredential() {
		return nil
	}
	// Acquire sequenceMu read lock before ticketMu/ticketCall so global lock order
	// stays strictly sequenceMu -> ticketMu -> apiGate (preventing AB-BA deadlock
	// with CheckAndRefreshCookie holding sequenceMu.Lock()).
	ctx, unlock := c.beginSequence(ctx, false)
	defer unlock()
	autoSource := AutomaticRequestSource(ctx)
	for {
		credHash := c.currentCredHash()
		if credHash == "" {
			return nil
		}
		now := c.nowFunc()

		c.ticketMu.Lock()
		if c.ticketCredHash == credHash && c.ticketValue != "" && now.Before(c.ticketRefreshAt) {
			c.ticketMu.Unlock()
			return nil
		}
		if c.ticketRetryHash == credHash && !c.ticketRetryAfter.IsZero() && now.Before(c.ticketRetryAfter) {
			c.ticketMu.Unlock()
			return nil
		}
		if call := c.ticketCall; call != nil && call.credHash == credHash {
			c.ticketMu.Unlock()
			select {
			case <-ctx.Done():
				return &SiteError{
					Site:     site.Bilibili,
					Kind:     ErrKindNetwork,
					Endpoint: webTicketEndpointPath,
					Message:  "请求已取消",
					Err:      ctx.Err(),
				}
			case <-call.done:
				if call.err != nil {
					if call.callerCanceled {
						if ctx.Err() != nil {
							return &SiteError{
								Site:     site.Bilibili,
								Kind:     ErrKindNetwork,
								Endpoint: webTicketEndpointPath,
								Message:  "请求已取消",
								Err:      ctx.Err(),
							}
						}
						continue
					}
					// Do not leak a source-scoped automatic quota/backoff rejection
					// onto concurrent manual ("") or isolated ("live") waiters.
					if (IsKind(call.err, ErrKindQuota) || IsKind(call.err, ErrKindBackoff)) && autoSource != call.autoSource {
						continue
					}
					return call.err
				}
				return nil
			}
		}

		startGen := c.ticketGen
		call := &webTicketCall{
			credHash:   credHash,
			autoSource: autoSource,
			done:       make(chan struct{}),
		}
		c.ticketCall = call
		c.ticketMu.Unlock()

		return c.executeWebTicketCall(ctx, call, startGen)
	}
}

func (c *Client) executeWebTicketCall(ctx context.Context, call *webTicketCall, startGen uint64) (err error) {
	defer func() {
		canceled := ctx.Err() != nil
		c.ticketMu.Lock()
		call.err = err
		call.callerCanceled = canceled
		if c.ticketCall == call {
			c.ticketCall = nil
		}
		close(call.done)
		c.ticketMu.Unlock()
	}()

	wt, fetchErr := c.fetchWebTicket(ctx, false)
	if fetchErr != nil {
		// Distinguish caller cancellation/deadline from HTTP client APITimeout
		// (net/http's timeoutError satisfies errors.Is(err, context.DeadlineExceeded)
		// even when caller ctx.Err() == nil); client timeouts must fail-open + cooldown.
		if ctx.Err() != nil {
			return fetchErr
		}
		if isFatalWebTicketError(fetchErr) {
			return fetchErr
		}
		c.recordWebTicketFailure(call.credHash, startGen)
		return nil
	}

	c.storeWebTicket(call.credHash, startGen, wt)
	if wt.ImgKey != "" && wt.SubKey != "" {
		c.seedWBIKeysIfStale(wt.ImgKey, wt.SubKey)
	}
	return nil
}

func (c *Client) storeWebTicket(credHash string, expectedGen uint64, wt WebTicket) {
	if credHash == "" || !isSafeWebTicketValue(wt.Ticket) {
		return
	}
	now := c.nowFunc()
	margin := webTicketRefreshMargin
	if lifetime := time.Duration(wt.TTL) * time.Second; lifetime > 0 && margin > lifetime/4 {
		margin = lifetime / 4
	}
	refreshAt := wt.ExpiresAt.Add(-margin)
	if !refreshAt.After(now) {
		// Guard against skewed server created_at causing a hot refresh loop.
		minRefresh := now.Add(time.Minute)
		if wt.ExpiresAt.After(minRefresh) {
			refreshAt = minRefresh
		} else {
			refreshAt = wt.ExpiresAt
		}
	}

	c.ticketMu.Lock()
	defer c.ticketMu.Unlock()
	if c.ticketGen != expectedGen {
		return
	}
	if cur := c.currentCredHash(); cur == "" || cur != credHash {
		return
	}
	c.ticketCredHash = credHash
	c.ticketValue = wt.Ticket
	c.ticketExpiresUnix = wt.ExpiresAt.Unix()
	c.ticketExpiresAt = wt.ExpiresAt
	c.ticketRefreshAt = refreshAt
	c.ticketRetryAfter = time.Time{}
	c.ticketRetryHash = ""
}

func (c *Client) recordWebTicketFailure(credHash string, expectedGen uint64) {
	if credHash == "" {
		return
	}
	until := c.nowFunc().Add(webTicketFailCooldown)
	c.ticketMu.Lock()
	defer c.ticketMu.Unlock()
	if c.ticketGen != expectedGen {
		return
	}
	if cur := c.currentCredHash(); cur == "" || cur != credHash {
		return
	}
	c.ticketRetryHash = credHash
	c.ticketRetryAfter = until
}

func (c *Client) clearWebTicketState() {
	c.ticketMu.Lock()
	c.ticketGen++
	c.ticketCredHash = ""
	c.ticketValue = ""
	c.ticketExpiresUnix = 0
	c.ticketExpiresAt = time.Time{}
	c.ticketRefreshAt = time.Time{}
	c.ticketRetryAfter = time.Time{}
	c.ticketRetryHash = ""
	c.ticketMu.Unlock()
}

func (c *Client) currentCredHash() string {
	return hashCredSig(c.currentCredSig())
}

func hashCredSig(sig string) string {
	sig = strings.TrimSpace(sig)
	if sig == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(sig))
	return hex.EncodeToString(sum[:])
}

func (c *Client) activeWebTicket(baseCookieHeader string) (string, int64) {
	credHash := hashCredSig(baseCookieHeader)
	if credHash == "" {
		return "", 0
	}
	now := c.nowFunc()
	c.ticketMu.Lock()
	defer c.ticketMu.Unlock()
	if c.ticketCredHash != credHash || c.ticketValue == "" {
		return "", 0
	}
	if !now.Before(c.ticketExpiresAt) {
		return "", 0
	}
	return c.ticketValue, c.ticketExpiresUnix
}

func (c *Client) buildCookieHeader(skipTicket bool) string {
	if c.credStore == nil {
		return ""
	}
	base := c.credStore.CookieHeader()
	if base == "" || skipTicket {
		return base
	}
	ticket, expiresUnix := c.activeWebTicket(base)
	if ticket == "" {
		return base
	}
	return overlayWebTicketCookies(base, ticket, expiresUnix)
}

func overlayWebTicketCookies(base, ticket string, expiresUnix int64) string {
	if !isSafeWebTicketValue(ticket) {
		return base
	}
	parts := strings.Split(base, ";")
	out := make([]string, 0, len(parts)+2)
	for _, raw := range parts {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if k, _, ok := strings.Cut(trimmed, "="); ok {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == "bili_ticket" || lk == "bili_ticket_expires" {
				continue
			}
		}
		out = append(out, trimmed)
	}
	out = append(out, "bili_ticket="+ticket)
	if expiresUnix > 0 {
		out = append(out, "bili_ticket_expires="+strconv.FormatInt(expiresUnix, 10))
	}
	return strings.Join(out, "; ")
}

func isSafeWebTicketValue(v string) bool {
	if v == "" || len(v) > webTicketMaxValueLength {
		return false
	}
	for i := 0; i < len(v); i++ {
		ch := v[i]
		if ch <= 0x20 || ch >= 0x7f || ch == ';' {
			return false
		}
	}
	return true
}

func isFatalWebTicketError(err error) bool {
	if err == nil {
		return false
	}
	switch KindOf(err) {
	case ErrKindAuthRequired, ErrKindRiskControl, ErrKindRateLimited, ErrKindQuota, ErrKindBackoff:
		return true
	default:
		return false
	}
}

func isWebTicketError(err error) bool {
	var se *SiteError
	return errors.As(err, &se) && strings.Contains(se.Endpoint, webTicketEndpointPath)
}

func shouldFallbackNavToWebTicket(ctx context.Context, navErr error) bool {
	if navErr == nil || ctx.Err() != nil {
		return false
	}
	var se *SiteError
	if !errors.As(navErr, &se) {
		return false
	}
	// Never re-invoke GenWebTicket if the error already originated from GenWebTicket itself.
	if isWebTicketError(navErr) {
		return false
	}
	if se.HTTPStatus == http.StatusPreconditionFailed || se.Code == -412 {
		return true
	}
	// Caller ctx.Err() == nil above guarantees client APITimeout/ResponseHeaderTimeout
	// falls back cleanly while caller cancellation/deadline stops immediately.
	return se.Kind == ErrKindNetwork
}

func (c *Client) fallbackWBIKeysFromWebTicket(ctx context.Context, navErr error) (string, error) {
	credHash := c.currentCredHash()
	c.ticketMu.Lock()
	startGen := c.ticketGen
	c.ticketMu.Unlock()

	wt, tErr := c.fetchWebTicket(ctx, false)
	if tErr != nil {
		if ctx.Err() != nil {
			return "", tErr
		}
		if isFatalWebTicketError(tErr) {
			return "", tErr
		}
		return "", navErr
	}
	if credHash != "" {
		c.storeWebTicket(credHash, startGen, wt)
	}
	mixin := MixinKey(wt.ImgKey, wt.SubKey)
	if mixin == "" {
		return "", &SiteError{
			Site:     site.Bilibili,
			Kind:     ErrKindSchemaChanged,
			Endpoint: webTicketEndpointPath,
			Message:  "无法从 GenWebTicket 响应提取有效的 WBI 密钥",
		}
	}
	c.setWBIKeysFresh(wt.ImgKey, wt.SubKey)
	return mixin, nil
}
