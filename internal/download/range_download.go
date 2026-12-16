package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	jitterrand "math/rand/v2"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// networkPauseError signals that segmented range retries or full resets reached
// their upper bound and the task should pause with reason "network" if the
// caller does not recover via a fallback stream. Returning this typed error
// instead of mutating Task.Status mid-task prevents SQLite status poisoning
// when a caller recovers (e.g. Douyin OriginalURLs falling back to VideoURLs
// or a non-fatal cover/page failure).
type networkPauseError struct {
	message string
	err     error
}

func (e *networkPauseError) Error() string {
	if e.message != "" {
		return e.message
	}
	if e.err != nil {
		return e.err.Error()
	}
	return "已暂停（网络）"
}

func (e *networkPauseError) Unwrap() error {
	return e.err
}

// redirectBlockedError tags a per-candidate blocked redirect error (e.g. a CDN
// mirror returning 302 to an off-allowlist domain) while preserving the
// underlying *site.Error{Kind: ErrKindBlocked} via Unwrap.
type redirectBlockedError struct {
	err error
}

func (e *redirectBlockedError) Error() string {
	if e != nil && e.err != nil {
		return e.err.Error()
	}
	return "媒体重定向被安全策略拦截"
}

func (e *redirectBlockedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

const (
	mediaHostCooldownMaxEntries  = 256
	mediaHostRedirectBlockedTTL  = 15 * time.Minute
	mediaHostTransportFailedTTL  = 5 * time.Minute
	minSegmentProgressResetBytes = 64 << 10
	maxPartialProgressResets     = 64
)

type mediaHostCooldownKey struct {
	site site.ID
	host string
}

type mediaHostCooldownEntry struct {
	recordedAt time.Time
	expiresAt  time.Time
}

func canonicalMediaHostKey(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	hostname := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if hostname == "" {
		return ""
	}
	port := strings.TrimSpace(u.Port())
	if port == "" || port == "80" || port == "443" {
		return hostname
	}
	return strings.ToLower(strings.TrimSpace(u.Host))
}

// noteFailedMediaHost records a bounded per-site cooldown for an origin media
// host that recently redirected off-allowlist or failed at the transport layer,
// so subsequent streams and tasks try healthier mirrors first without weakening
// redirect or host allowlist policies.
func (m *Manager) noteFailedMediaHost(siteID site.ID, rawURL string, ttl time.Duration) {
	if m == nil || ttl <= 0 {
		return
	}
	host := canonicalMediaHostKey(rawURL)
	if host == "" {
		return
	}
	sid := normalizeDownloadSite(string(siteID))
	now := m.nowUTC()
	exp := now.Add(ttl)

	m.hostCooldownMu.Lock()
	if m.hostCooldowns == nil {
		m.hostCooldowns = make(map[mediaHostCooldownKey]mediaHostCooldownEntry)
	}
	key := mediaHostCooldownKey{site: sid, host: host}
	if prev, ok := m.hostCooldowns[key]; ok && prev.expiresAt.After(exp) {
		exp = prev.expiresAt
	}
	m.hostCooldowns[key] = mediaHostCooldownEntry{
		recordedAt: now,
		expiresAt:  exp,
	}
	if len(m.hostCooldowns) > mediaHostCooldownMaxEntries {
		for k, v := range m.hostCooldowns {
			if !v.expiresAt.After(now) {
				delete(m.hostCooldowns, k)
			}
		}
		for len(m.hostCooldowns) > mediaHostCooldownMaxEntries {
			var (
				evictKey mediaHostCooldownKey
				evictVal mediaHostCooldownEntry
				hasEvict bool
			)
			for k, v := range m.hostCooldowns {
				if !hasEvict || v.expiresAt.Before(evictVal.expiresAt) ||
					(v.expiresAt.Equal(evictVal.expiresAt) && v.recordedAt.Before(evictVal.recordedAt)) {
					evictKey = k
					evictVal = v
					hasEvict = true
				}
			}
			if !hasEvict {
				break
			}
			delete(m.hostCooldowns, evictKey)
		}
	}
	m.hostCooldownMu.Unlock()
}

// noteHealthyMediaHost clears any active cooldown for rawURL's origin host once
// it successfully delivers media bytes.
func (m *Manager) noteHealthyMediaHost(siteID site.ID, rawURL string) {
	if m == nil {
		return
	}
	host := canonicalMediaHostKey(rawURL)
	if host == "" {
		return
	}
	sid := normalizeDownloadSite(string(siteID))
	m.hostCooldownMu.Lock()
	if len(m.hostCooldowns) > 0 {
		delete(m.hostCooldowns, mediaHostCooldownKey{site: sid, host: host})
	}
	m.hostCooldownMu.Unlock()
}

// orderMediaURLsByHealth stably moves candidate URLs whose origin host is
// currently in per-site cooldown behind healthy candidates, preserving the
// caller's original priority order among healthy hosts and never dropping URLs.
func (m *Manager) orderMediaURLsByHealth(siteID site.ID, urls []string) []string {
	if m == nil || len(urls) <= 1 {
		return urls
	}
	sid := normalizeDownloadSite(string(siteID))
	now := m.nowUTC()

	m.hostCooldownMu.Lock()
	if len(m.hostCooldowns) == 0 {
		m.hostCooldownMu.Unlock()
		return urls
	}
	var cooled map[string]mediaHostCooldownEntry
	for k, v := range m.hostCooldowns {
		if !v.expiresAt.After(now) {
			delete(m.hostCooldowns, k)
			continue
		}
		if k.site != sid {
			continue
		}
		if cooled == nil {
			cooled = make(map[string]mediaHostCooldownEntry)
		}
		cooled[k.host] = v
	}
	m.hostCooldownMu.Unlock()
	if len(cooled) == 0 {
		return urls
	}

	type candidate struct {
		url    string
		cooled bool
		entry  mediaHostCooldownEntry
	}
	items := make([]candidate, len(urls))
	anyCooled := false
	for i, raw := range urls {
		entry, bad := cooled[canonicalMediaHostKey(raw)]
		if bad {
			anyCooled = true
		}
		items[i] = candidate{url: raw, cooled: bad, entry: entry}
	}
	if !anyCooled {
		return urls
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].cooled != items[j].cooled {
			return !items[i].cooled
		}
		if items[i].cooled {
			if !items[i].entry.expiresAt.Equal(items[j].entry.expiresAt) {
				return items[i].entry.expiresAt.Before(items[j].entry.expiresAt)
			}
			if !items[i].entry.recordedAt.Equal(items[j].entry.recordedAt) {
				return items[i].entry.recordedAt.Before(items[j].entry.recordedAt)
			}
		}
		return false
	})
	ordered := make([]string, len(items))
	for i, it := range items {
		ordered[i] = it.url
	}
	return ordered
}

type mediaTransportKey struct {
	site           site.ID
	allowLocalhost bool
}

type segmentResult struct {
	newOffset              int64
	totalSize              int64
	done                   bool
	truncatedToZero        bool
	rangeNotSatisfiable    bool
	representationMismatch bool
	finalHost              string
	redirectBlocked        bool
	redirectStatus         int
}

type rangeDownloadSpec struct {
	site           site.ID
	role           string
	validateURL    func(string) error
	applyHeaders   func(*http.Request)
	doRequest      func(*http.Request) (*http.Response, error)
	wrapBody       func(io.ReadCloser) io.ReadCloser
	checkDisguised bool
	reuseVerified  bool
	updateFinalRow bool
	allRejectedMsg string
}

func (m *Manager) bilibiliRangeSpec() rangeDownloadSpec {
	var mediaClient *http.Client
	if m.client != nil {
		mediaClient, _ = m.client.MediaHTTPClient()
	}
	if mediaClient == nil {
		mediaClient = m.transportHTTPClient(site.BilibiliMediaTransport(false))
	}
	return rangeDownloadSpec{
		site: site.Bilibili,
		validateURL: func(raw string) error {
			if m.client != nil {
				return m.client.ValidateMediaURL(raw)
			}
			return nil
		},
		applyHeaders: func(req *http.Request) {
			req.Header.Set("User-Agent", site.DefaultUserAgent)
			req.Header.Set("Referer", site.BilibiliDefaultReferer)
		},
		doRequest: mediaClient.Do,
		wrapBody: func(rc io.ReadCloser) io.ReadCloser {
			if m.client != nil {
				return m.client.WrapMediaReader(rc)
			}
			return rc
		},
		reuseVerified:  true,
		updateFinalRow: true,
		allRejectedMsg: "站点只返回了不受支持的第三方媒体节点，请稍后重试",
	}
}

func (m *Manager) transportRangeSpec(transport site.MediaTransportSpec, role string, reuseVerified bool) rangeDownloadSpec {
	httpClient := m.transportHTTPClient(transport)
	return rangeDownloadSpec{
		site:         transport.Site,
		role:         role,
		validateURL:  transport.ValidateURL,
		applyHeaders: transport.ApplyHeaders,
		doRequest:    httpClient.Do,
		wrapBody: func(rc io.ReadCloser) io.ReadCloser {
			return site.WrapIdleReadCloser(rc, 20*time.Second, func() error {
				return errors.New("media read idle timeout")
			})
		},
		checkDisguised: true,
		reuseVerified:  reuseVerified,
	}
}

func (m *Manager) downloadStreamWithRefresh(
	ctx context.Context,
	urls []string,
	finalPath string,
	t *Task,
	refreshURLs func() ([]string, error),
) (int64, string, error) {
	n, sha, _, err := m.downloadRangeWithRefresh(ctx, m.bilibiliRangeSpec(), urls, finalPath, t, refreshURLs)
	return n, sha, err
}

// downloadFileWithRange downloads from candidate URLs into finalPath via <finalPath>.part,
// using 8 MiB closed-interval Range requests, per-segment retry with exponential backoff + URL rotation,
// and Content-Range verification (data-and-cache.md §2.4).
func (m *Manager) downloadFileWithRange(ctx context.Context, urls []string, finalPath string, t *Task) (int64, string, error) {
	n, sha, _, err := m.downloadRange(ctx, m.bilibiliRangeSpec(), urls, finalPath, t)
	return n, sha, err
}

func (m *Manager) fetchSingleSegment(
	ctx context.Context,
	targetURL string,
	partPath string,
	offset int64,
	endByte int64,
	knownTotal int64,
	t *Task,
) (segmentResult, error) {
	relFile := taskRelativePath(t, strings.TrimSuffix(partPath, ".part"))
	relID := taskFileIdentity(relFile)
	res, _, err := m.fetchRangeSegment(ctx, m.bilibiliRangeSpec(), targetURL, partPath, relID, "", offset, endByte, knownTotal, t)
	return res, err
}

func (m *Manager) downloadWithTransportRefresh(
	ctx context.Context,
	transport site.MediaTransportSpec,
	urls []string,
	finalPath string,
	role string,
	t *Task,
	refreshURLs func() ([]string, error),
) (int64, string, error) {
	n, sha, _, err := m.downloadRangeWithRefresh(ctx, m.transportRangeSpec(transport, role, true), urls, finalPath, t, refreshURLs)
	return n, sha, err
}

func (m *Manager) downloadWithTransportRefreshCT(
	ctx context.Context,
	transport site.MediaTransportSpec,
	urls []string,
	finalPath string,
	role string,
	t *Task,
	refreshURLs func() ([]string, error),
) (int64, string, string, error) {
	return m.downloadRangeWithRefresh(ctx, m.transportRangeSpec(transport, role, false), urls, finalPath, t, refreshURLs)
}

func (m *Manager) downloadRangeWithRefresh(
	ctx context.Context,
	spec rangeDownloadSpec,
	urls []string,
	finalPath string,
	t *Task,
	refreshURLs func() ([]string, error),
) (int64, string, string, error) {
	n, sha, ct, meta, err := m.downloadRangeAttemptWithBlocked(ctx, spec, urls, finalPath, t)
	if err == nil {
		return n, sha, ct, nil
	}
	if refreshURLs == nil || ctx.Err() != nil || IsHLSPlaylistStreamError(err) {
		return 0, "", "", err
	}
	isUnavailable := site.IsKind(err, site.ErrKindUnavailable)
	isExpired := site.IsKind(err, site.ErrKindForbidden) || isUnavailable
	isZeroByteNet := isZeroByteNetworkRetryExhausted(n, err, meta.failedHosts)
	var redirErr *redirectBlockedError
	isRedirectBlocked := (isUnavailable && isRedirectBlockedUnavailable(err)) || errors.As(err, &redirErr)
	// Refresh at most once when URLs expired (403, 404, 410), all CDN
	// candidates redirected off-allowlist, or all initial CDN mirrors
	// failed with network errors at 0 bytes (dead-mirror recovery).
	if isExpired || isZeroByteNet || isRedirectBlocked {
		freshURLs, rErr := refreshURLs()
		if rErr != nil {
			if ctx.Err() != nil {
				return 0, "", "", ctx.Err()
			}
			if isSiteStopError(rErr) || isStorageError(rErr) || (isExpired && site.IsKind(rErr, site.ErrKindUnavailable)) {
				return 0, "", "", rErr
			}
			return 0, "", "", err
		}
		if len(freshURLs) == 0 {
			return 0, "", "", err
		}
		// Skip redundant second downloadRange when refresh returned only URLs
		// that already failed (e.g. identical 0-byte network URLs, re-signed
		// 404/410 URLs pointing to the same canonical media resource, or freshly
		// signed URLs targeting the exact same dead/redirect-blocked hosts).
		// Filter only against candidates that actually returned ErrKindUnavailable
		// so a preceding 403/5xx primary URL still retries with its fresh signature.
		if isZeroByteNet && allURLsAlreadyTried(freshURLs, urls) {
			return 0, "", "", err
		}
		if isUnavailable && !isRedirectBlocked {
			freshURLs = filterUntriedUnavailableURLs(freshURLs, meta.unavailableURLs)
			if len(freshURLs) == 0 {
				return 0, "", "", err
			}
		} else if !isRedirectBlocked && len(meta.unavailableURLs) > 0 {
			if filtered := filterUntriedUnavailableURLs(freshURLs, meta.unavailableURLs); len(filtered) > 0 {
				freshURLs = filtered
			}
		}
		if (isZeroByteNet || isRedirectBlocked) && allValidURLsOnFailedHosts(freshURLs, meta.failedHosts, spec.validateURL) {
			return 0, "", "", err
		}
		candidates := excludeRedirectBlockedHosts(freshURLs, meta.redirectBlockedHosts, spec.validateURL)
		ordered := deprioritizeFailedHosts(candidates, meta.failedHosts)
		return m.downloadRange(ctx, spec, ordered, finalPath, t)
	}
	return 0, "", "", err
}

func isZeroByteNetworkRetryExhausted(offset int64, err error, failedHosts map[string]bool) bool {
	if offset != 0 || err == nil || len(failedHosts) == 0 {
		return false
	}
	var np *networkPauseError
	if errors.As(err, &np) {
		return true
	}
	return classifyDownloadError(err) == site.ErrKindNetwork
}

func isRedirectBlockedUnavailable(err error) bool {
	var se *site.Error
	if !errors.As(err, &se) || se == nil || se.Kind != site.ErrKindUnavailable || se.Err == nil {
		return false
	}
	return site.IsKind(se.Err, site.ErrKindBlocked)
}

func allValidURLsOnFailedHosts(freshURLs []string, failedHosts map[string]bool, validateURL func(string) error) bool {
	if len(failedHosts) == 0 {
		return false
	}
	for _, raw := range freshURLs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if validateURL != nil && validateURL(raw) != nil {
			continue
		}
		if !urlMatchesFailedHost(raw, failedHosts) {
			return false
		}
	}
	// Every valid refreshed URL landed on a host already proven failed (or all
	// refreshed URLs failed validation), so a second full attempt is redundant.
	return true
}

var reDownloadLogURL = regexp.MustCompile(`(?i)https?://[^\s"'<>` + "`" + `]+`)

func sanitizeDownloadLogCause(err error) string {
	if err == nil {
		return ""
	}
	msg := ""
	var se *site.Error
	if errors.As(err, &se) && se != nil {
		msg = se.Error()
		if se.Err != nil {
			inner := site.UnwrapURLError(se.Err).Error()
			if inner != "" && !strings.Contains(msg, inner) {
				msg += ": " + inner
			}
		}
	} else {
		msg = site.UnwrapURLError(err).Error()
	}
	msg = reDownloadLogURL.ReplaceAllString(msg, "[URL]")
	msg = strings.Join(strings.Fields(msg), " ")
	if runes := []rune(msg); len(runes) > 240 {
		msg = string(runes[:240])
	}
	return msg
}

func addFailedHost(failedHosts map[string]bool, rawURL, finalHost string) {
	if failedHosts == nil {
		return
	}
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil {
		if h := strings.ToLower(strings.TrimSpace(u.Host)); h != "" {
			failedHosts[h] = true
		}
		port := u.Port()
		if port == "" || port == "80" || port == "443" {
			if hn := strings.ToLower(strings.TrimSpace(u.Hostname())); hn != "" {
				failedHosts[hn] = true
			}
		}
		if fh := strings.ToLower(strings.TrimSpace(finalHost)); fh != "" && fh != strings.ToLower(strings.TrimSpace(u.Hostname())) {
			failedHosts[fh] = true
		}
		return
	}
	if fh := strings.ToLower(strings.TrimSpace(finalHost)); fh != "" {
		failedHosts[fh] = true
	}
}

func taskLogID(t *Task) string {
	if t == nil {
		return "-"
	}
	if id := strings.TrimSpace(t.TaskID); id != "" {
		return id
	}
	if t.ProgressOwner != nil {
		if id := strings.TrimSpace(t.ProgressOwner.TaskID); id != "" {
			return id
		}
	}
	return "-"
}

func (m *Manager) logDownloadAttemptFailure(
	siteID site.ID,
	t *Task,
	relFile string,
	offset int64,
	rawURL string,
	finalHost string,
	attempt int,
	errKind string,
	httpStatus int,
	err error,
) {
	originHost := ""
	if u, pErr := url.Parse(strings.TrimSpace(rawURL)); pErr == nil {
		originHost = strings.ToLower(strings.TrimSpace(u.Hostname()))
	}
	host := strings.ToLower(strings.TrimSpace(finalHost))
	if host == "" {
		host = originHost
	}
	if host == "" {
		host = "-"
	}
	siteLabel := strings.TrimSpace(string(siteID))
	if siteLabel == "" {
		siteLabel = "-"
	}
	cause := sanitizeDownloadLogCause(err)
	if originHost != "" && originHost != host {
		m.logf("WARN", "download segment fail: site=%s task=%s file=%s host=%s origin_host=%s offset=%d attempt=%d kind=%s http=%d cause=%s",
			siteLabel, taskLogID(t), relFile, host, originHost, offset, attempt, errKind, httpStatus, cause)
		return
	}
	m.logf("WARN", "download segment fail: site=%s task=%s file=%s host=%s offset=%d attempt=%d kind=%s http=%d cause=%s",
		siteLabel, taskLogID(t), relFile, host, offset, attempt, errKind, httpStatus, cause)
}

func allURLsAlreadyTried(freshURLs, triedURLs []string) bool {
	tried := make(map[string]bool, len(triedURLs))
	for _, u := range triedURLs {
		if u = strings.TrimSpace(u); u != "" {
			tried[u] = true
		}
	}
	hasFresh := false
	for _, u := range freshURLs {
		if u = strings.TrimSpace(u); u != "" {
			hasFresh = true
			if !tried[u] {
				return false
			}
		}
	}
	return hasFresh
}

var ephemeralMediaSignatureQueryParams = map[string]bool{
	"expires":     true,
	"ssig":        true,
	"deadline":    true,
	"sign":        true,
	"signature":   true,
	"x-expires":   true,
	"x-signature": true,
	"auth_key":    true,
	"t":           true,
	"e":           true,
	"osign":       true,
	"timestamp":   true,
}

// canonicalMediaResourceKey normalizes a media URL down to its underlying
// resource identity by lowercasing scheme/host (stripping default ports),
// sorting remaining query parameters, stripping only ephemeral signature and
// expiry parameters, and recursively canonicalizing nested URL-valued
// redirector parameters (such as Weibo's video.weibo.com/media/play?livephoto=...).
// Resource-identifying parameters (video_id, ratio, KID, format, name, etc.)
// are preserved so distinct resources are never collapsed.
func canonicalMediaResourceKey(rawURL string) string {
	return canonicalMediaResourceKeyDepth(rawURL, 0)
}

func canonicalMediaResourceKeyDepth(rawURL string, depth int) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return trimmed
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	hostname := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if hostname == "" {
		return trimmed
	}
	port := strings.TrimSpace(u.Port())
	host := hostname
	if port != "" && !((scheme == "http" && port == "80") || (scheme == "https" && port == "443")) {
		host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	path := u.EscapedPath()

	rawQuery, qErr := url.ParseQuery(u.RawQuery)
	if qErr != nil {
		return trimmed
	}
	normQuery := make(url.Values, len(rawQuery))
	for k, vals := range rawQuery {
		lowK := strings.ToLower(strings.TrimSpace(k))
		if ephemeralMediaSignatureQueryParams[lowK] {
			continue
		}
		normVals := make([]string, len(vals))
		for i, v := range vals {
			if depth < 2 && lowK == "livephoto" {
				lowV := strings.ToLower(strings.TrimSpace(v))
				if strings.HasPrefix(lowV, "http://") || strings.HasPrefix(lowV, "https://") {
					normVals[i] = canonicalMediaResourceKeyDepth(v, depth+1)
					continue
				}
			}
			normVals[i] = v
		}
		if len(normVals) > 1 {
			sort.Strings(normVals)
		}
		normQuery[k] = normVals
	}

	encodedQuery := normQuery.Encode()
	if encodedQuery != "" {
		return scheme + "://" + host + path + "?" + encodedQuery
	}
	return scheme + "://" + host + path
}

// filterUntriedUnavailableURLs drops refreshed URLs whose canonical media
// resource key was already attempted in triedURLs, avoiding duplicate terminal
// HTTP 404/410 requests when a refresh only regenerates ephemeral signatures.
func filterUntriedUnavailableURLs(freshURLs, triedURLs []string) []string {
	tried := make(map[string]bool, len(triedURLs))
	for _, u := range triedURLs {
		if key := canonicalMediaResourceKey(u); key != "" {
			tried[key] = true
		}
	}
	out := make([]string, 0, len(freshURLs))
	seenFresh := make(map[string]bool, len(freshURLs))
	for _, raw := range freshURLs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		key := canonicalMediaResourceKey(trimmed)
		if key != "" && (tried[key] || seenFresh[key]) {
			continue
		}
		if key != "" {
			seenFresh[key] = true
		}
		out = append(out, raw)
	}
	return out
}

// excludeRedirectBlockedHosts filters out URLs whose origin host was already
// proven redirectBlocked in the initial attempt whenever at least one valid
// alternate host exists in urls; falls back to the original slice only if
// every valid URL is on a blocked host.
func excludeRedirectBlockedHosts(urls []string, blockedHosts map[string]bool, validateURL func(string) error) []string {
	if len(urls) == 0 || len(blockedHosts) == 0 {
		return urls
	}
	alt := make([]string, 0, len(urls))
	hasValidAlt := false
	for _, raw := range urls {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if urlMatchesFailedHost(trimmed, blockedHosts) {
			continue
		}
		if validateURL != nil && validateURL(trimmed) != nil {
			continue
		}
		alt = append(alt, raw)
		hasValidAlt = true
	}
	if !hasValidAlt {
		return urls
	}
	return alt
}

func deprioritizeFailedHosts(urls []string, failedHosts map[string]bool) []string {
	if len(urls) <= 1 || len(failedHosts) == 0 {
		return urls
	}
	healthy := make([]string, 0, len(urls))
	failed := make([]string, 0, len(urls))
	for _, raw := range urls {
		if urlMatchesFailedHost(raw, failedHosts) {
			failed = append(failed, raw)
		} else {
			healthy = append(healthy, raw)
		}
	}
	if len(healthy) == 0 || len(failed) == 0 {
		return urls
	}
	return append(healthy, failed...)
}

func urlMatchesFailedHost(raw string, failedHosts map[string]bool) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	if host := strings.ToLower(strings.TrimSpace(u.Host)); host != "" && failedHosts[host] {
		return true
	}
	port := u.Port()
	if port == "" || port == "80" || port == "443" {
		if hostname := strings.ToLower(strings.TrimSpace(u.Hostname())); hostname != "" && failedHosts[hostname] {
			return true
		}
	}
	return false
}

func (m *Manager) downloadRange(
	ctx context.Context,
	spec rangeDownloadSpec,
	urls []string,
	finalPath string,
	t *Task,
) (int64, string, string, error) {
	n, sha, ct, _, err := m.downloadRangeAttempt(ctx, spec, urls, finalPath, t)
	return n, sha, ct, err
}

type rangeAttemptMeta struct {
	failedHosts          map[string]bool
	redirectBlockedHosts map[string]bool
	unavailableURLs      []string
}

func (m *Manager) downloadRangeAttempt(
	ctx context.Context,
	spec rangeDownloadSpec,
	urls []string,
	finalPath string,
	t *Task,
) (int64, string, string, map[string]bool, error) {
	n, sha, ct, meta, err := m.downloadRangeAttemptWithBlocked(ctx, spec, urls, finalPath, t)
	return n, sha, ct, meta.failedHosts, err
}

func (m *Manager) downloadRangeAttemptWithBlocked(
	ctx context.Context,
	spec rangeDownloadSpec,
	urls []string,
	finalPath string,
	t *Task,
) (int64, string, string, rangeAttemptMeta, error) {
	var cleanURLs []string
	var lastValidateErr error
	rejectedNodes := 0
	for _, u := range urls {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if spec.validateURL != nil {
			if vErr := spec.validateURL(u); vErr != nil {
				lastValidateErr = vErr
				rejectedNodes++
				continue
			}
		}
		cleanURLs = append(cleanURLs, u)
	}
	cleanURLs = m.orderMediaURLsByHealth(spec.site, cleanURLs)
	if len(cleanURLs) == 0 {
		if rejectedNodes > 0 {
			if spec.allRejectedMsg != "" {
				return 0, "", "", rangeAttemptMeta{unavailableURLs: append([]string(nil), urls...)}, &site.Error{
					Site:    spec.site,
					Kind:    site.ErrKindUnavailable,
					Message: spec.allRejectedMsg,
				}
			}
			if lastValidateErr != nil {
				return 0, "", "", rangeAttemptMeta{}, lastValidateErr
			}
		}
		return 0, "", "", rangeAttemptMeta{}, &site.Error{
			Site:    spec.site,
			Kind:    site.ErrKindUnavailable,
			Message: "下载地址列表为空",
		}
	}

	root, rel := filepath.Dir(finalPath), filepath.Base(finalPath)
	if t.ItemDir != "" {
		root = t.ItemDir
		r, err := filepath.Rel(root, finalPath)
		if err != nil {
			return 0, "", "", rangeAttemptMeta{}, err
		}
		rel = filepath.ToSlash(r)
	}
	if _, err := library.ResolveItemPath(root, rel); err != nil {
		return 0, "", "", rangeAttemptMeta{}, err
	}
	if _, err := library.ResolveItemPath(root, rel+".part"); err != nil {
		return 0, "", "", rangeAttemptMeta{}, err
	}
	if err := m.claimTaskFile(t, root, rel, finalPath); err != nil {
		return 0, "", "", rangeAttemptMeta{}, err
	}
	if err := ctx.Err(); err != nil {
		return 0, "", "", rangeAttemptMeta{}, err
	}

	relID := taskFileIdentity(rel)
	trimmedRel := taskRelativePath(t, trimStagingSuffixes(finalPath))
	trimmedID := taskFileIdentity(trimmedRel)

	// A nonempty file alone is not proof of completion. Reuse only a verified
	// checkpoint with its original length (and hash, when available).
	if spec.reuseVerified {
		for _, file := range t.Files {
			if taskFileIdentity(file.Path) == relID && file.TotalBytes > 0 && library.VerifyMediaFile(root, library.MediaFile{Path: rel, Bytes: file.TotalBytes, SHA256: file.SHA256}, true) {
				sha, sz, err := hashFileSHA256(finalPath)
				return sz, sha, "", rangeAttemptMeta{}, err
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(finalPath), 0o700); err != nil {
		return 0, "", "", rangeAttemptMeta{}, err
	}

	m.mu.Lock()
	chunkSize := m.chunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultRangeChunkSize
	}
	backoffScale := m.backoffScale
	if backoffScale <= 0 {
		backoffScale = time.Second
	}
	m.mu.Unlock()

	partPath := finalPath + ".part"
	attemptFile := filepath.Base(finalPath)
	if spec.checkDisguised {
		attemptFile = trimmedRel
	}

	var offset int64
	if info, err := os.Stat(partPath); err == nil && !info.IsDir() {
		offset = info.Size()
	}

	// Only constrain knownTotal from persisted progress when resuming an existing
	// non-empty .part file on disk. A fresh download (offset == 0) must adopt the
	// server's authoritative total so fallback streams (e.g. Douyin OriginalURLs
	// falling back to transcoded VideoURLs) or pre-poisoned tasks auto-heal.
	var totalSize int64 = -1
	if offset > 0 {
		for _, file := range t.Files {
			if taskFileIdentity(file.Path) == relID && file.TotalBytes > 0 {
				totalSize = file.TotalBytes
				break
			}
		}
		if totalSize < 0 && trimmedID != "" && trimmedID != relID {
			for _, file := range t.Files {
				if taskFileIdentity(file.Path) == trimmedID && file.TotalBytes > 0 {
					totalSize = file.TotalBytes
					break
				}
			}
		}
	}
	if totalSize > 0 && offset > totalSize {
		if err := os.Truncate(partPath, 0); err != nil {
			return 0, "", "", rangeAttemptMeta{}, err
		}
		offset = 0
		totalSize = -1
	}

	var contentType string
	var activeURL string
	urlIdx := 0
	segRetries := 0
	partialProgressResets := 0
	minProgressResetBytes := min(int64(minSegmentProgressResetBytes), max(chunkSize/4, int64(1)))
	activeURLRetried := false
	redirectBlockedCount := 0
	fullResets := 0
	var lastErr error
	var lastRecoverableErr error
	var meta rangeAttemptMeta
	recordFailedHost := func(rawURL, finalHost string) {
		if meta.failedHosts == nil {
			meta.failedHosts = make(map[string]bool)
		}
		addFailedHost(meta.failedHosts, rawURL, finalHost)
	}
	recordRedirectBlockedHost := func(rawURL string) {
		if hostKey := canonicalMediaHostKey(rawURL); hostKey != "" {
			if meta.redirectBlockedHosts == nil {
				meta.redirectBlockedHosts = make(map[string]bool)
			}
			meta.redirectBlockedHosts[hostKey] = true
		}
	}
	visitedCand := make([]bool, len(cleanURLs))
	visitedCount := 0
	markCandidateVisited := func(idx int) {
		slot := idx % len(cleanURLs)
		if !visitedCand[slot] {
			visitedCand[slot] = true
			visitedCount++
		}
	}
	resetVisited := func() {
		clear(visitedCand)
		visitedCount = 0
	}
	skipRedirectBlockedSinglePass := func() {
		for steps := 0; steps < len(cleanURLs) && visitedCount < len(cleanURLs) && len(meta.redirectBlockedHosts) > 0; steps++ {
			slot := urlIdx % len(cleanURLs)
			if visitedCand[slot] {
				urlIdx++
				continue
			}
			nextHost := canonicalMediaHostKey(cleanURLs[slot])
			if nextHost == "" || !meta.redirectBlockedHosts[nextHost] {
				break
			}
			markCandidateVisited(slot)
			urlIdx++
			redirectBlockedCount++
		}
	}
	skipRedirectBlockedRotation := func() {
		if len(meta.redirectBlockedHosts) == 0 {
			return
		}
		for skipped := 0; skipped < len(cleanURLs); skipped++ {
			nextHost := canonicalMediaHostKey(cleanURLs[urlIdx%len(cleanURLs)])
			if nextHost == "" || !meta.redirectBlockedHosts[nextHost] {
				break
			}
			urlIdx++
		}
	}
	resetPartialState := func() {
		offset = 0
		totalSize = -1
		contentType = ""
		activeURL = ""
		activeURLRetried = false
		partialProgressResets = 0
		resetVisited()
		t.TotalBytes = 0
		for i := range t.Files {
			fid := taskFileIdentity(t.Files[i].Path)
			if fid == relID || (trimmedID != "" && fid == trimmedID) {
				t.Files[i].DownloadedBytes = 0
				t.Files[i].TotalBytes = 0
			}
		}
	}

	for {
		if ctx.Err() != nil {
			return offset, "", "", meta, ctx.Err()
		}
		if totalSize > 0 && offset == totalSize {
			break
		}

		currSlot := urlIdx % len(cleanURLs)
		targetURL := cleanURLs[currSlot]
		endByte := offset + chunkSize - 1
		if totalSize > 0 && endByte >= totalSize {
			endByte = totalSize - 1
		}

		res, ct, err := m.fetchRangeSegment(ctx, spec, targetURL, partPath, relID, trimmedID, offset, endByte, totalSize, t)
		if err == nil {
			m.noteHealthyMediaHost(spec.site, targetURL)
			activeURL = targetURL
			if ct != "" {
				contentType = ct
			}
			offset = res.newOffset
			if res.totalSize > 0 {
				totalSize = res.totalSize
				t.TotalBytes = totalSize
			}
			for i := range t.Files {
				fid := taskFileIdentity(t.Files[i].Path)
				if fid == relID || (trimmedID != "" && fid == trimmedID) {
					t.Files[i].DownloadedBytes = offset
					if totalSize > 0 {
						t.Files[i].TotalBytes = totalSize
					}
				}
			}
			segRetries = 0
			partialProgressResets = 0
			activeURLRetried = false
			redirectBlockedCount = 0
			lastRecoverableErr = nil
			resetVisited()
			if res.done || (totalSize > 0 && offset >= totalSize) {
				break
			}
			continue
		}

		lastErr = err
		errKind := classifyDownloadError(err)
		httpStatus := 0
		var se *site.Error
		if errors.As(err, &se) {
			httpStatus = se.HTTPStatus
		}

		// Per-candidate blocked redirect (e.g. a VOD mirror returning 302 to an
		// off-allowlist third-party domain): record the blocked origin host and
		// skip any remaining candidate URLs sharing that same origin host in
		// this attempt without sleeping. Dial-time private/loopback IP blocks
		// have redirectBlocked == false and still stop immediately below.
		if res.redirectBlocked {
			if httpStatus == 0 && res.redirectStatus > 0 {
				httpStatus = res.redirectStatus
			}
			markCandidateVisited(currSlot)
			segRetries++
			urlIdx++
			redirectBlockedCount++
			recordFailedHost(targetURL, res.finalHost)
			recordRedirectBlockedHost(targetURL)
			m.noteFailedMediaHost(spec.site, targetURL, mediaHostRedirectBlockedTTL)
			m.recordAttemptHost(t, attemptFile, offset, targetURL, res.finalHost, segRetries, errKind, httpStatus)
			m.logDownloadAttemptFailure(spec.site, t, attemptFile, offset, targetURL, res.finalHost, segRetries, errKind, httpStatus, err)
			skipRedirectBlockedSinglePass()
			if visitedCount >= len(cleanURLs) {
				if lastRecoverableErr == nil && redirectBlockedCount >= len(cleanURLs) && spec.allRejectedMsg != "" {
					return offset, "", "", meta, &site.Error{
						Site:       spec.site,
						Kind:       site.ErrKindUnavailable,
						HTTPStatus: httpStatus,
						Message:    spec.allRejectedMsg,
						Err:        lastErr,
					}
				}
				if lastRecoverableErr != nil {
					return offset, "", "", meta, lastRecoverableErr
				}
				return offset, "", "", meta, &redirectBlockedError{err: lastErr}
			}
			continue
		}

		// Risk control (412 / -352 / -412), rate limit (429), auth required (401), blocked, schema changed, or storage: stop immediately without retry.
		if errKind == site.ErrKindRiskControl || errKind == site.ErrKindRateLimited || errKind == site.ErrKindAuthRequired || errKind == site.ErrKindBlocked || errKind == site.ErrKindSchemaChanged || isStorageError(err) {
			m.recordAttemptHost(t, attemptFile, offset, targetURL, res.finalHost, segRetries+1, errKind, httpStatus)
			m.logDownloadAttemptFailure(spec.site, t, attemptFile, offset, targetURL, res.finalHost, segRetries+1, errKind, httpStatus, err)
			return offset, "", "", meta, err
		}

		// Rotated candidate (or stale on-disk .part) returned a valid 206 with a
		// different total size or 416 because this candidate serves a different
		// representation (e.g. .jpeg -> .webp): cleanly reset .part to byte 0 and
		// restart on this healthy candidate without burning segRetries, sleeping,
		// or poisoning its CDN cooldown. If the exact same active URL changed its
		// own size mid-stream, treat it as a faulty host and rotate away.
		if res.representationMismatch || (res.rangeNotSatisfiable && (activeURL == "" || targetURL != activeURL)) {
			prevOffset := offset
			prevTotal := totalSize
			sameActiveURL := activeURL != "" && targetURL == activeURL
			resetPartialState()
			fullResets++
			segRetries = 0
			redirectBlockedCount = 0
			lastRecoverableErr = err
			if sameActiveURL {
				urlIdx++
				skipRedirectBlockedRotation()
				recordFailedHost(targetURL, res.finalHost)
				m.noteFailedMediaHost(spec.site, targetURL, mediaHostTransportFailedTTL)
				status := httpStatus
				if status == 0 {
					status = http.StatusPartialContent
				}
				m.recordAttemptHost(t, attemptFile, offset, targetURL, res.finalHost, fullResets, site.ErrKindNetwork, status)
				m.logDownloadAttemptFailure(spec.site, t, attemptFile, offset, targetURL, res.finalHost, fullResets, site.ErrKindNetwork, status, err)
			} else {
				resetHost := strings.ToLower(strings.TrimSpace(res.finalHost))
				if resetHost == "" {
					resetHost = canonicalMediaHostKey(targetURL)
				}
				if resetHost == "" {
					resetHost = "-"
				}
				siteLabel := strings.TrimSpace(string(spec.site))
				if siteLabel == "" {
					siteLabel = "-"
				}
				m.logf("INFO", "download representation reset: site=%s task=%s file=%s host=%s old_total=%d new_total=%d offset=%d reset=%d",
					siteLabel, taskLogID(t), attemptFile, resetHost, prevTotal, res.totalSize, prevOffset, fullResets)
			}
			if fullResets >= 5 {
				return offset, "", "", meta, &networkPauseError{
					message: "已暂停（网络）：候选文件大小变化且重试已达上限",
					err:     lastErr,
				}
			}
			continue
		}

		// Subsequent segment returned 200 OK instead of 206 or 416 on the active URL: truncate .part, rotate URL, and count towards 5-reset limit.
		if res.truncatedToZero {
			resetPartialState()
			fullResets++
			segRetries = 0
			redirectBlockedCount = 0
			urlIdx++
			skipRedirectBlockedRotation()
			lastRecoverableErr = err
			recordFailedHost(targetURL, res.finalHost)
			m.noteFailedMediaHost(spec.site, targetURL, mediaHostTransportFailedTTL)
			status := httpStatus
			if status == 0 {
				status = http.StatusOK
			}
			m.recordAttemptHost(t, attemptFile, offset, targetURL, res.finalHost, fullResets, site.ErrKindNetwork, status)
			m.logDownloadAttemptFailure(spec.site, t, attemptFile, offset, targetURL, res.finalHost, fullResets, site.ErrKindNetwork, status, err)
			if fullResets >= 5 {
				return offset, "", "", meta, &networkPauseError{
					message: "已暂停（网络）：节点不支持分段续传且重试已达上限",
					err:     lastErr,
				}
			}
			continue
		}

		// Expired/forbidden URL (403, 404, 410): rotate through remaining candidate URLs once without sleeping.
		if errKind == site.ErrKindForbidden || errKind == site.ErrKindUnavailable {
			markCandidateVisited(currSlot)
			segRetries++
			urlIdx++
			lastRecoverableErr = err
			recordFailedHost(targetURL, res.finalHost)
			if errKind == site.ErrKindUnavailable {
				meta.unavailableURLs = append(meta.unavailableURLs, targetURL)
			}
			m.recordAttemptHost(t, attemptFile, offset, targetURL, res.finalHost, segRetries, errKind, httpStatus)
			m.logDownloadAttemptFailure(spec.site, t, attemptFile, offset, targetURL, res.finalHost, segRetries, errKind, httpStatus, err)
			skipRedirectBlockedSinglePass()
			if visitedCount >= len(cleanURLs) {
				return offset, "", "", meta, lastErr
			}
			continue
		}

		// Transport error (premature EOF, timeout, reset, 5xx): keep written bytes,
		// retry the active representation once before rotating across candidates
		// when offset > 0, and bound zero-progress/trickle retries to 5 with backoff.
		// Meaningful forward progress (>= minProgressResetBytes) resets segRetries up
		// to maxPartialProgressResets consecutive interruptions so mid-segment resets
		// (e.g. CDN HTTP/2 INTERNAL_ERROR every 512 KiB) finish cleanly without
		// spurious network pauses while still bounding pathological trickle loops.
		progressBytes := res.newOffset - offset
		wroteProgress := progressBytes > 0
		offset = res.newOffset
		if res.totalSize > 0 {
			totalSize = res.totalSize
		}
		partialCapReached := partialProgressResets >= maxPartialProgressResets
		meaningfulProgress := progressBytes >= minProgressResetBytes && !partialCapReached
		if wroteProgress {
			activeURL = targetURL
			if ct != "" {
				contentType = ct
			}
			if !partialCapReached {
				activeURLRetried = false
			}
			for i := range t.Files {
				fid := taskFileIdentity(t.Files[i].Path)
				if fid == relID || (trimmedID != "" && fid == trimmedID) {
					t.Files[i].DownloadedBytes = offset
					if totalSize > 0 {
						t.Files[i].TotalBytes = totalSize
					}
				}
			}
		}
		var logAttempt int
		var backoffUnits int64
		if meaningfulProgress {
			segRetries = 0
			partialProgressResets++
			logAttempt = 1
			backoffUnits = 1
		} else {
			segRetries++
			logAttempt = segRetries
			backoffUnits = int64(1 << (segRetries - 1))
			if backoffUnits > 16 {
				backoffUnits = 16
			}
		}
		retrySameURL := !partialCapReached && offset > 0 && !activeURLRetried && len(cleanURLs) > 1 && ((activeURL != "" && targetURL == activeURL) || (activeURL == "" && urlIdx == 0))
		if retrySameURL {
			activeURLRetried = true
		} else if meaningfulProgress && len(cleanURLs) == 1 {
			// Sole candidate URL is actively making forward progress: keep retrying it
			// without placing it in host cooldown.
		} else {
			markCandidateVisited(currSlot)
			urlIdx++
			skipRedirectBlockedRotation()
			recordFailedHost(targetURL, res.finalHost)
			m.noteFailedMediaHost(spec.site, targetURL, mediaHostTransportFailedTTL)
		}
		lastRecoverableErr = err
		m.recordAttemptHost(t, attemptFile, offset, targetURL, res.finalHost, logAttempt, errKind, httpStatus)
		m.logDownloadAttemptFailure(spec.site, t, attemptFile, offset, targetURL, res.finalHost, logAttempt, errKind, httpStatus, err)
		if segRetries >= 5 {
			recordFailedHost(targetURL, res.finalHost)
			m.noteFailedMediaHost(spec.site, targetURL, mediaHostTransportFailedTTL)
			return offset, "", "", meta, &networkPauseError{
				message: "已暂停（网络）：分段重试已达上限",
				err:     lastErr,
			}
		}

		// Exponential backoff: 1, 2, 4, 8, 16 units (1 unit on meaningful forward progress)
		sleepDur := time.Duration(backoffUnits) * backoffScale
		sleepDur = time.Duration(float64(sleepDur) * (0.8 + 0.4*jitterrand.Float64()))
		select {
		case <-ctx.Done():
			return offset, "", "", meta, ctx.Err()
		case <-time.After(sleepDur):
		}
	}

	shaHex, actualSize, err := hashFileSHA256(partPath)
	if err != nil {
		return offset, "", "", meta, err
	}
	if totalSize > 0 && actualSize != totalSize {
		return actualSize, "", "", meta, &site.Error{
			Site:    spec.site,
			Kind:    site.ErrKindNetwork,
			Message: fmt.Sprintf("文件大小校验不一致: 实际 %d != 预期 %d", actualSize, totalSize),
		}
	}

	if err := os.Rename(partPath, finalPath); err != nil {
		return actualSize, "", "", meta, err
	}
	for i := range t.Files {
		if taskFileIdentity(t.Files[i].Path) == relID {
			t.Files[i].DownloadedBytes, t.Files[i].TotalBytes = actualSize, actualSize
			t.Files[i].SHA256 = shaHex
			if spec.updateFinalRow {
				t.Files[i].Status = "completed"
			}
		}
	}
	if spec.updateFinalRow || spec.reuseVerified {
		m.persistTaskProgress(*t)
	}
	return actualSize, shaHex, contentType, meta, nil
}

func (m *Manager) fetchRangeSegment(
	ctx context.Context,
	spec rangeDownloadSpec,
	targetURL string,
	partPath string,
	relID string,
	trimmedID string,
	offset int64,
	endByte int64,
	knownTotal int64,
	t *Task,
) (segRes segmentResult, contentType string, retErr error) {
	var finalHost string
	defer func() {
		if segRes.finalHost == "" && finalHost != "" {
			segRes.finalHost = finalHost
		}
	}()
	if spec.validateURL != nil {
		if err := spec.validateURL(targetURL); err != nil {
			return segmentResult{newOffset: offset}, "", err
		}
	}
	safeEndpoint := site.SanitizeEndpoint(targetURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return segmentResult{newOffset: offset}, "", &site.Error{
			Site:     spec.site,
			Kind:     site.ErrKindBadRequest,
			Endpoint: safeEndpoint,
			Message:  "媒体请求构造失败",
			Err:      site.UnwrapURLError(err),
		}
	}
	if spec.applyHeaders != nil {
		spec.applyHeaders(req)
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, endByte))

	resp, err := spec.doRequest(req)
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		finalHost = strings.TrimSpace(resp.Request.URL.Hostname())
	}
	if err != nil {
		isRedirectResp := resp != nil && resp.StatusCode >= 300 && resp.StatusCode < 400
		redirectStatus := 0
		if isRedirectResp {
			redirectStatus = resp.StatusCode
		}
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if isRedirectResp || finalHost == "" {
			var ue *url.Error
			if errors.As(err, &ue) && ue.URL != "" {
				if parsed, pErr := url.Parse(ue.URL); pErr == nil && parsed.Hostname() != "" {
					finalHost = strings.TrimSpace(parsed.Hostname())
				}
			}
		}
		var se *site.Error
		if errors.As(err, &se) {
			return segmentResult{
				newOffset:       offset,
				finalHost:       finalHost,
				redirectBlocked: isRedirectResp && se.Kind == site.ErrKindBlocked,
				redirectStatus:  redirectStatus,
			}, "", se
		}
		return segmentResult{newOffset: offset, finalHost: finalHost}, "", &site.Error{
			Site:     spec.site,
			Kind:     site.ErrKindNetwork,
			Endpoint: safeEndpoint,
			Message:  "媒体下载连接失败",
			Err:      site.UnwrapURLError(err),
		}
	}
	defer resp.Body.Close()

	// Handle 416 Range Not Satisfiable when offset > 0 by truncating .part and restarting.
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && offset > 0 {
		if tErr := os.Truncate(partPath, 0); tErr != nil && !os.IsNotExist(tErr) {
			return segmentResult{newOffset: offset}, "", tErr
		}
		return segmentResult{newOffset: 0, truncatedToZero: true, rangeNotSatisfiable: true}, "", &site.Error{
			Site:       spec.site,
			Kind:       site.ErrKindNetwork,
			HTTPStatus: resp.StatusCode,
			Endpoint:   safeEndpoint,
			Message:    "Range 416，重置分段文件",
		}
	}
	if resp.StatusCode >= 400 {
		return segmentResult{newOffset: offset}, "", mapMediaHTTPStatus(spec.site, resp.StatusCode, safeEndpoint)
	}

	rawCT := strings.TrimSpace(resp.Header.Get("Content-Type"))
	role := spec.role
	if role == "" {
		for _, file := range t.Files {
			fid := taskFileIdentity(file.Path)
			if (fid == relID || (trimmedID != "" && fid == trimmedID)) && file.Role != "" {
				role = file.Role
				break
			}
		}
	}
	isImage := role == "image" || role == "cover" || role == "image_nowm"
	sniffOctetStreamImage := false
	if spec.checkDisguised {
		if err := rejectDisguisedMediaContentType(spec.site, rawCT, role, resp.StatusCode); err != nil {
			return segmentResult{newOffset: offset}, rawCT, err
		}
	} else if isImage {
		mediaType, _, parseErr := mime.ParseMediaType(rawCT)
		if parseErr != nil {
			mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(rawCT, ";", 2)[0]))
		}
		mediaType = strings.ToLower(strings.TrimSpace(mediaType))
		switch {
		case strings.HasPrefix(mediaType, "image/"):
			// Valid image MIME type.
		case mediaType == "application/octet-stream":
			sniffOctetStreamImage = true
		default:
			return segmentResult{newOffset: offset}, rawCT, &site.Error{
				Site:    spec.site,
				Kind:    site.ErrKindSchemaChanged,
				Message: "图片响应不是 image/*",
			}
		}
	}

	var expectedSegLen int64 = -1
	totalSize := knownTotal
	doneAfterThis := false
	openFlags := os.O_CREATE | os.O_WRONLY
	seekToOffset := false

	switch resp.StatusCode {
	case http.StatusPartialContent:
		cr := strings.TrimSpace(resp.Header.Get("Content-Range"))
		if cr == "" {
			return segmentResult{newOffset: offset}, rawCT, &site.Error{Site: spec.site, Kind: site.ErrKindNetwork, Message: "206 响应缺少 Content-Range"}
		}
		start, end, total, ok := parseContentRange(cr)
		if !ok || start != offset || end < start || end > endByte || total <= end {
			return segmentResult{newOffset: offset}, rawCT, &site.Error{
				Site:    spec.site,
				Kind:    site.ErrKindNetwork,
				Message: fmt.Sprintf("Content-Range 校验失败: %q (offset=%d, knownTotal=%d)", cr, offset, knownTotal),
			}
		}
		expectedSegLen = end - start + 1
		if resp.ContentLength >= 0 && resp.ContentLength != expectedSegLen {
			return segmentResult{newOffset: offset}, rawCT, &site.Error{Site: spec.site, Kind: site.ErrKindNetwork, Message: "分段 Content-Length 与区间长度不一致"}
		}
		if isImage && total > MaxImageFileBytes {
			return segmentResult{newOffset: offset}, rawCT, &site.Error{
				Site:    spec.site,
				Kind:    site.ErrKindSchemaChanged,
				Message: "图片超过 128 MiB",
			}
		}
		if knownTotal > 0 && total != knownTotal {
			if offset > 0 {
				if tErr := os.Truncate(partPath, 0); tErr != nil && !os.IsNotExist(tErr) {
					return segmentResult{newOffset: offset}, rawCT, tErr
				}
				return segmentResult{newOffset: 0, totalSize: total, representationMismatch: true}, rawCT, &site.Error{
					Site:       spec.site,
					Kind:       site.ErrKindNetwork,
					HTTPStatus: http.StatusPartialContent,
					Message:    fmt.Sprintf("候选文件总大小不一致 (%d != %d)，已重置断点从头下载", total, knownTotal),
				}
			}
			return segmentResult{newOffset: offset}, rawCT, &site.Error{
				Site:    spec.site,
				Kind:    site.ErrKindNetwork,
				Message: fmt.Sprintf("Content-Range 校验失败: %q (offset=%d, knownTotal=%d)", cr, offset, knownTotal),
			}
		}
		if total > 0 {
			totalSize = total
		}
		if totalSize > 0 && end+1 >= totalSize {
			doneAfterThis = true
		}
		seekToOffset = true

	case http.StatusOK:
		if offset > 0 {
			// Subsequent segment returned 200 OK instead of 206: truncate .part, rotate node, and retry from 0 (data-and-cache.md §2.4).
			_ = os.Remove(partPath)
			return segmentResult{newOffset: 0, truncatedToZero: true}, rawCT, &site.Error{
				Site:       spec.site,
				Kind:       site.ErrKindNetwork,
				HTTPStatus: http.StatusOK,
				Message:    "节点未返回 206 Partial Content，已截断从头重试",
			}
		}
		if resp.ContentLength <= 0 {
			return segmentResult{newOffset: offset}, rawCT, &site.Error{Site: spec.site, Kind: site.ErrKindNetwork, Message: "完整响应缺少有效的 Content-Length"}
		}
		expectedSegLen = resp.ContentLength
		totalSize = resp.ContentLength
		doneAfterThis = true
		openFlags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC

	default:
		return segmentResult{newOffset: offset}, rawCT, mapMediaHTTPStatus(spec.site, resp.StatusCode, safeEndpoint)
	}

	// Reject oversized images before opening or truncating .part on disk.
	if isImage && totalSize > MaxImageFileBytes {
		return segmentResult{newOffset: offset}, rawCT, &site.Error{
			Site:    spec.site,
			Kind:    site.ErrKindSchemaChanged,
			Message: "图片超过 128 MiB",
		}
	}

	f, err := os.OpenFile(partPath, openFlags, 0o600)
	if err != nil {
		return segmentResult{newOffset: offset}, rawCT, err
	}
	if seekToOffset {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			return segmentResult{newOffset: offset}, rawCT, err
		}
	}

	wrapped := resp.Body
	if spec.wrapBody != nil {
		wrapped = spec.wrapBody(resp.Body)
	}
	defer wrapped.Close()
	reader := io.LimitReader(wrapped, expectedSegLen+1)

	buf := make([]byte, 64*1024)
	var segWritten int64
	written := offset
	checkedHead := !spec.checkDisguised || offset > 0
	var octetHead []byte
	octetSniffPending := sniffOctetStreamImage && offset < 12
	if octetSniffPending && offset > 0 {
		if rf, oErr := os.Open(partPath); oErr == nil {
			prefix := make([]byte, offset)
			rn, _ := io.ReadFull(rf, prefix)
			_ = rf.Close()
			if rn > 0 {
				octetHead = append(octetHead, prefix[:rn]...)
			}
		}
	}
	if totalSize > 0 {
		t.TotalBytes = totalSize
	} else if resp.ContentLength > 0 {
		t.TotalBytes = offset + resp.ContentLength
	}

	progressAt := time.Now()
	progressBytes := offset
	for {
		nr, rErr := reader.Read(buf)
		if nr > 0 {
			if !checkedHead {
				checkedHead = true
				if !isImage && looksLikeHLSPlaylistBody(buf[:nr]) {
					_ = f.Close()
					_ = os.Remove(partPath)
					return segmentResult{newOffset: 0}, rawCT, newHLSPlaylistStreamError(spec.site, resp.StatusCode, "EXTM3U")
				}
				if looksLikeDisguisedTextBody(buf[:nr]) {
					_ = f.Close()
					_ = os.Remove(partPath)
					return segmentResult{newOffset: 0}, rawCT, &site.Error{
						Site:       spec.site,
						Kind:       site.ErrKindSchemaChanged,
						HTTPStatus: resp.StatusCode,
						Message:    "媒体响应正文为 HTML 或 JSON 文本，已拒绝写入",
					}
				}
			}
			if octetSniffPending {
				need := 64 - len(octetHead)
				if need > 0 {
					take := min(need, nr)
					octetHead = append(octetHead, buf[:take]...)
				}
				if len(octetHead) >= 12 || rErr == io.EOF {
					octetSniffPending = false
					if _, ok := site.SniffImageMagicBytes(octetHead); !ok {
						_ = f.Close()
						_ = os.Remove(partPath)
						return segmentResult{newOffset: 0}, rawCT, &site.Error{
							Site:       spec.site,
							Kind:       site.ErrKindSchemaChanged,
							HTTPStatus: resp.StatusCode,
							Message:    "octet-stream 图片响应未通过文件头魔数校验",
						}
					}
				}
			}
			if segWritten+int64(nr) > expectedSegLen {
				_ = f.Close()
				if tErr := os.Truncate(partPath, offset); tErr != nil {
					return segmentResult{newOffset: offset}, rawCT, tErr
				}
				return segmentResult{newOffset: offset, totalSize: totalSize}, rawCT, &site.Error{Site: spec.site, Kind: site.ErrKindNetwork, Message: "分段正文超出声明区间"}
			}
			nw, wErr := f.Write(buf[:nr])
			if wErr != nil {
				_ = f.Close()
				return segmentResult{newOffset: written, totalSize: totalSize}, rawCT, wErr
			}
			segWritten += int64(nw)
			written += int64(nw)
			t.BytesDownloaded = written
			if t.TotalBytes > 0 {
				t.Progress = float64(written) / float64(t.TotalBytes)
				if t.Progress > 0.99 {
					t.Progress = 0.99
				}
			}
		}
		if elapsed := time.Since(progressAt); elapsed >= time.Second {
			speed := int64(float64(written-progressBytes) / elapsed.Seconds())
			for i := range t.Files {
				fid := taskFileIdentity(t.Files[i].Path)
				if fid == relID || (trimmedID != "" && fid == trimmedID) {
					t.Files[i].DownloadedBytes = written
					t.Files[i].TotalBytes = t.TotalBytes
					t.Files[i].SpeedBps = speed
					t.Files[i].Status = "downloading"
				}
			}
			m.persistTaskProgress(*t)
			progressAt = time.Now()
			progressBytes = written
		}

		if rErr != nil {
			if rErr == io.EOF {
				if octetSniffPending {
					octetSniffPending = false
					if _, ok := site.SniffImageMagicBytes(octetHead); !ok {
						_ = f.Close()
						_ = os.Remove(partPath)
						return segmentResult{newOffset: 0}, rawCT, &site.Error{
							Site:       spec.site,
							Kind:       site.ErrKindSchemaChanged,
							HTTPStatus: resp.StatusCode,
							Message:    "octet-stream 图片响应未通过文件头魔数校验",
						}
					}
				}
				break
			}
			_ = f.Sync()
			_ = f.Close()
			return segmentResult{newOffset: written, totalSize: totalSize}, rawCT, &site.Error{
				Site:     spec.site,
				Kind:     site.ErrKindNetwork,
				Endpoint: safeEndpoint,
				Message:  "媒体分段读取中断",
				Err:      site.UnwrapURLError(rErr),
			}
		}
	}

	if err := f.Sync(); err != nil {
		_ = f.Close()
		return segmentResult{newOffset: written, totalSize: totalSize}, rawCT, err
	}
	if err := f.Close(); err != nil {
		return segmentResult{newOffset: written, totalSize: totalSize}, rawCT, err
	}

	if expectedSegLen >= 0 && segWritten != expectedSegLen {
		return segmentResult{newOffset: written, totalSize: totalSize}, rawCT, &site.Error{
			Site:     spec.site,
			Kind:     site.ErrKindNetwork,
			Endpoint: safeEndpoint,
			Message:  fmt.Sprintf("分段字节未读满: 实读 %d < 预期 %d", segWritten, expectedSegLen),
		}
	}

	return segmentResult{
		newOffset: written,
		totalSize: totalSize,
		done:      doneAfterThis,
	}, rawCT, nil
}

func newGuardedMediaTransport(siteID site.ID, allowLocalhost bool) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	guard := site.NewGuardedMediaDialer(siteID, allowLocalhost, dialer, "已拦截内网或回环媒体节点地址")
	return &http.Transport{
		Proxy:                 guard.Proxy,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext:           guard.DialContext,
	}
}

func makeMediaRedirectCheck(spec site.MediaTransportSpec) func(req *http.Request, via []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return &site.Error{
				Site:    spec.Site,
				Kind:    site.ErrKindBlocked,
				Message: "媒体重定向超过 5 跳上限",
			}
		}
		if err := spec.ValidateRedirectURL(req.URL.String()); err != nil {
			return err
		}
		spec.ApplyHeaders(req)
		return nil
	}
}

func newTransportHTTPClient(spec site.MediaTransportSpec) *http.Client {
	return &http.Client{
		Transport:     newGuardedMediaTransport(spec.Site, spec.AllowLocalhost),
		CheckRedirect: makeMediaRedirectCheck(spec),
	}
}

func (m *Manager) transportHTTPClient(spec site.MediaTransportSpec) *http.Client {
	key := mediaTransportKey{site: spec.Site, allowLocalhost: spec.AllowLocalhost}
	m.mu.Lock()
	if m.transports == nil {
		m.transports = make(map[mediaTransportKey]*http.Transport)
	}
	tr, ok := m.transports[key]
	if !ok {
		tr = newGuardedMediaTransport(spec.Site, spec.AllowLocalhost)
		m.transports[key] = tr
	}
	mediaWrap := m.mediaWrap
	m.mu.Unlock()

	var rt http.RoundTripper = tr
	if mediaWrap != nil {
		rt = mediaWrap(tr)
	}
	return &http.Client{
		Transport:     rt,
		CheckRedirect: makeMediaRedirectCheck(spec),
	}
}

func parseContentRange(cr string) (start, end, total int64, ok bool) {
	cr = strings.TrimSpace(cr)
	if !strings.HasPrefix(strings.ToLower(cr), "bytes ") {
		return 0, 0, 0, false
	}
	rest := strings.TrimSpace(cr[6:])
	slashIdx := strings.IndexByte(rest, '/')
	if slashIdx <= 0 {
		return 0, 0, 0, false
	}
	rangePart := rest[:slashIdx]
	totalPart := rest[slashIdx+1:]
	dashIdx := strings.IndexByte(rangePart, '-')
	if dashIdx <= 0 {
		return 0, 0, 0, false
	}
	sVal, err1 := strconv.ParseInt(strings.TrimSpace(rangePart[:dashIdx]), 10, 64)
	eVal, err2 := strconv.ParseInt(strings.TrimSpace(rangePart[dashIdx+1:]), 10, 64)
	if err1 != nil || err2 != nil || sVal < 0 || eVal < sVal {
		return 0, 0, 0, false
	}
	var tVal int64 = -1
	if totalPart != "*" {
		parsedTotal, err3 := strconv.ParseInt(strings.TrimSpace(totalPart), 10, 64)
		if err3 != nil || parsedTotal <= 0 {
			return 0, 0, 0, false
		}
		tVal = parsedTotal
	}
	return sVal, eVal, tVal, true
}

func mapMediaHTTPStatus(siteID site.ID, status int, endpoint string) *site.Error {
	endpoint = site.SanitizeEndpoint(endpoint)
	switch status {
	case 401:
		return &site.Error{Site: siteID, Kind: site.ErrKindAuthRequired, HTTPStatus: status, Endpoint: endpoint, Message: "媒体需要登录凭证 (401)"}
	case 403:
		return &site.Error{Site: siteID, Kind: site.ErrKindForbidden, HTTPStatus: status, Endpoint: endpoint, Message: "媒体访问被拒绝 (403)"}
	case 404, 410:
		return &site.Error{Site: siteID, Kind: site.ErrKindUnavailable, HTTPStatus: status, Endpoint: endpoint, Message: fmt.Sprintf("媒体资源已失效 (%d)", status)}
	case 412, 418, 432:
		return &site.Error{Site: siteID, Kind: site.ErrKindRiskControl, HTTPStatus: status, Endpoint: endpoint, Message: fmt.Sprintf("媒体请求触发风控 (%d)", status)}
	case 414, 429:
		return &site.Error{Site: siteID, Kind: site.ErrKindRateLimited, HTTPStatus: status, Endpoint: endpoint, Message: fmt.Sprintf("媒体请求触发限流 (%d)", status)}
	default:
		return &site.Error{Site: siteID, Kind: site.ErrKindNetwork, HTTPStatus: status, Endpoint: endpoint, Message: fmt.Sprintf("媒体 HTTP 状态异常 (%d)", status)}
	}
}
