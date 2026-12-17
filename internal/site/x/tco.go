package x

import (
	"context"
	"net"
	"net/url"
	"strings"

	"trace.invalid/trace/internal/site"
)

// AutomaticSourceLinkExpand is the automatic request source used when TRACE
// expands a body t.co short link in the background (x.md §4.1 正文短链). It is
// charged against the X automatic budget like any other unattended request.
const AutomaticSourceLinkExpand = "link_expand"

// NormalizeTCoShortURL validates a t.co short link taken from post text and
// returns its canonical https://t.co/<code> form. Only the exact host t.co with
// a single short-code path segment, no userinfo and no non-443 port is accepted;
// http:// is upgraded locally. Anything else returns "".
func NormalizeTCoShortURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.User != nil || !strings.EqualFold(u.Hostname(), "t.co") {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return ""
	}
	if port := u.Port(); port != "" && port != "443" {
		return ""
	}
	segs := site.SplitCleanPath(u.Path)
	if len(segs) != 1 || !reShortCode.MatchString(segs[0]) {
		return ""
	}
	return "https://t.co/" + segs[0]
}

// ExpandTCoTarget reads where a body t.co short link points without ever
// contacting the destination site. Unlike ResolveLink (which only accepts X
// targets for the parse entry), body links may point anywhere, so this method:
//
//   - only ever sends requests to t.co itself (exact host, HTTPS 443; loopback
//     /tco/<code> only when the client allows localhost for tests);
//   - sends no Cookie, Authorization, CSRF or transaction headers (shared
//     fetchShortLinkHop with the parse entry), through the no-redirect,
//     GuardedMediaDialer client with a 10 s per-hop timeout and a 64 KiB body cap;
//   - reads the target from the 3xx Location header or the HTTP 200
//     <meta http-equiv="refresh" content="0;URL=..."> page;
//   - follows further hops only while they stay on t.co (at most 5), and stops
//     at the first non-t.co target, which is returned but never requested;
//   - charges every hop to the automatic budget carried by ctx and to the serial
//     X pacing gate, and requires an active X login (INV-07) even though the
//     t.co request itself carries no credentials.
func (c *Client) ExpandTCoTarget(ctx context.Context, rawShortURL string) (string, error) {
	start, err := c.parseTCoShortURL(rawShortURL)
	if err != nil {
		return "", err
	}
	if err := c.RequireAuth("t.co"); err != nil {
		return "", err
	}
	cur := start
	for hop := 0; hop < maxShortLinkHops; hop++ {
		rawLoc, _, hopErr := c.fetchShortLinkHop(ctx, cur)
		if hopErr != nil {
			return "", hopErr
		}
		next, pErr := cur.Parse(strings.TrimSpace(rawLoc))
		if pErr != nil || next.Host == "" {
			return "", &site.Error{
				Site:     SiteID,
				Kind:     site.ErrKindUnavailable,
				Endpoint: sanitizeEndpointLabel(cur),
				Message:  "t.co 短链跳转地址格式无效",
			}
		}
		if c.isShortLinkURL(next) {
			nextShort, sErr := c.parseTCoShortURL(next.String())
			if sErr != nil {
				return "", sErr
			}
			if canonicalHopKey(nextShort) == canonicalHopKey(cur) {
				return "", &site.Error{
					Site:     SiteID,
					Kind:     site.ErrKindBlocked,
					Endpoint: sanitizeEndpointLabel(cur),
					Message:  "t.co 短链重定向陷入原地循环",
				}
			}
			cur = nextShort
			continue
		}
		target := safeTCoDestination(next)
		if target == "" {
			return "", &site.Error{
				Site:        SiteID,
				Kind:        site.ErrKindBlocked,
				Unsupported: true,
				Endpoint:    sanitizeEndpointLabel(cur),
				Message:     "t.co 短链指向的地址不安全，已忽略",
			}
		}
		return target, nil
	}
	return "", &site.Error{
		Site:    SiteID,
		Kind:    site.ErrKindBlocked,
		Message: "t.co 短链跳转超过 5 跳安全上限",
	}
}

// parseTCoShortURL accepts only t.co short links (plus loopback /tco/<code> for
// tests) and returns the HTTPS URL to request.
func (c *Client) parseTCoShortURL(raw string) (*url.URL, error) {
	bad := &site.Error{
		Site:    SiteID,
		Kind:    site.ErrKindBadRequest,
		Message: "仅支持展开 t.co 短链",
	}
	s := strings.TrimSpace(raw)
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil {
		return nil, bad
	}
	host := strings.ToLower(u.Hostname())
	if c.allowLocalhost && site.IsLoopbackHost(host) {
		segs := site.SplitCleanPath(u.Path)
		if (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) &&
			len(segs) == 2 && strings.EqualFold(segs[0], "tco") && reShortCode.MatchString(segs[1]) {
			cp := *u
			cp.RawQuery, cp.Fragment = "", ""
			return &cp, nil
		}
		return nil, bad
	}
	norm := NormalizeTCoShortURL(s)
	if norm == "" {
		return nil, bad
	}
	out, err := url.Parse(norm)
	if err != nil {
		return nil, bad
	}
	return out, nil
}

// safeTCoDestination returns a display-safe http(s) destination, rejecting
// userinfo, control characters, signed media URLs and forbidden media hosts.
func safeTCoDestination(u *url.URL) string {
	if u == nil || u.User != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.ContainsAny(host, " \t\r\n") {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()) {
		return ""
	}
	return SafePublicWebURL(u.String())
}
