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
	return canonicalMediaHostKeyParsed(u)
}

func canonicalMediaHostKeyParsed(u *url.URL) string {
	if u == nil {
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

// hostKeySet tracks normalized origin/redirect media host keys (lowercased
// hostname with default :80/:443 ports stripped, preserving non-default ports).
type hostKeySet map[string]bool

func (s *hostKeySet) addKey(hostKey string) {
	hostKey = strings.ToLower(strings.TrimSpace(hostKey))
	if hostKey == "" {
		return
	}
	if *s == nil {
		*s = make(hostKeySet)
	}
	(*s)[hostKey] = true
}

func (s *hostKeySet) addURL(rawURL string) {
	if key := canonicalMediaHostKey(rawURL); key != "" {
		s.addKey(key)
	}
}

func (s *hostKeySet) addFailure(rawURL, finalHost string) {
	originHostname := ""
	if u, err := url.Parse(strings.TrimSpace(rawURL)); err == nil {
		originHostname = strings.ToLower(strings.TrimSpace(u.Hostname()))
		if key := canonicalMediaHostKeyParsed(u); key != "" {
			s.addKey(key)
		}
	}
	fh := strings.ToLower(strings.TrimSpace(finalHost))
	if fh != "" && fh != originHostname {
		s.addKey(fh)
	}
}

func (s hostKeySet) containsURL(rawURL string) bool {
	if len(s) == 0 {
		return false
	}
	key := canonicalMediaHostKey(rawURL)
	return key != "" && s[key]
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
	site            site.ID
	role            string
	validateURL     func(string) error
	applyHeaders    func(*http.Request)
	doRequest       func(*http.Request) (*http.Response, error)
	wrapBody        func(io.ReadCloser) io.ReadCloser
	canonicalizeURL func(string) string
	checkDisguised  bool
	reuseVerified   bool
	updateFinalRow  bool
	allRejectedMsg  string
}

func (s rangeDownloadSpec) resourceKey(rawURL string) string {
	if s.canonicalizeURL != nil {
		return s.canonicalizeURL(rawURL)
	}
	return canonicalMediaResourceKey(rawURL)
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
		canonicalizeURL: canonicalMediaResourceKeyForSite(transport.Site),
		checkDisguised:  true,
		reuseVerified:   reuseVerified,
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
	sess := m.newRangeSession(spec, finalPath, t)
	n, sha, ct, _, err := sess.runAttempt(ctx, urls)
	if err == nil {
		return n, sha, ct, nil
	}
	ordered, shouldRetry, rErr := sess.refreshCandidates(ctx, urls, n, err, refreshURLs)
	if !shouldRetry {
		return 0, "", "", rErr
	}
	return m.downloadRange(ctx, spec, ordered, finalPath, t)
}

func isZeroByteNetworkRetryExhausted(offset int64, err error, failedHosts hostKeySet) bool {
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

func allValidURLsOnFailedHosts(freshURLs []string, failedHosts hostKeySet, validateURL func(string) error) bool {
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
		if !failedHosts.containsURL(raw) {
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
// sorting remaining query parameters, and stripping only ephemeral signature
// and expiry parameters. Resource-identifying parameters (video_id, ratio,
// KID, format, name, etc.) are preserved so distinct resources are never
// collapsed.
func canonicalMediaResourceKey(rawURL string) string {
	return canonicalMediaResourceKeyWithTransform(rawURL, nil)
}

func canonicalMediaResourceKeyForSite(siteID site.ID) func(string) string {
	switch siteID {
	case site.Weibo:
		return canonicalWeiboMediaResourceKey
	default:
		return canonicalMediaResourceKey
	}
}

// canonicalWeiboMediaResourceKey extends canonicalMediaResourceKey by
// recursively canonicalizing Weibo's nested livephoto redirector URL parameter
// (video.weibo.com/media/play?livephoto=...).
func canonicalWeiboMediaResourceKey(rawURL string) string {
	return canonicalWeiboMediaResourceKeyDepth(rawURL, 0)
}

func canonicalWeiboMediaResourceKeyDepth(rawURL string, depth int) string {
	return canonicalMediaResourceKeyWithTransform(rawURL, func(lowKey, val string) string {
		if depth < 2 && lowKey == "livephoto" {
			lowV := strings.ToLower(strings.TrimSpace(val))
			if strings.HasPrefix(lowV, "http://") || strings.HasPrefix(lowV, "https://") {
				return canonicalWeiboMediaResourceKeyDepth(val, depth+1)
			}
		}
		return val
	})
}

func canonicalMediaResourceKeyWithTransform(rawURL string, transformParam func(lowKey, val string) string) string {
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
			if transformParam != nil {
				normVals[i] = transformParam(lowK, v)
			} else {
				normVals[i] = v
			}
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
func filterUntriedUnavailableURLs(freshURLs, triedURLs []string, keyFn func(string) string) []string {
	if keyFn == nil {
		keyFn = canonicalMediaResourceKey
	}
	tried := make(map[string]bool, len(triedURLs))
	for _, u := range triedURLs {
		if key := keyFn(u); key != "" {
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
		key := keyFn(trimmed)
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
func excludeRedirectBlockedHosts(urls []string, blockedHosts hostKeySet, validateURL func(string) error) []string {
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
		if blockedHosts.containsURL(trimmed) {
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

func deprioritizeFailedHosts(urls []string, failedHosts hostKeySet) []string {
	if len(urls) <= 1 || len(failedHosts) == 0 {
		return urls
	}
	healthy := make([]string, 0, len(urls))
	failed := make([]string, 0, len(urls))
	for _, raw := range urls {
		if failedHosts.containsURL(raw) {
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

func (m *Manager) downloadRange(
	ctx context.Context,
	spec rangeDownloadSpec,
	urls []string,
	finalPath string,
	t *Task,
) (int64, string, string, error) {
	n, sha, ct, _, err := m.newRangeSession(spec, finalPath, t).runAttempt(ctx, urls)
	return n, sha, ct, err
}

type rangeAttemptMeta struct {
	failedHosts          hostKeySet
	redirectBlockedHosts hostKeySet
	unavailableURLs      []string
}

type rangeSession struct {
	mgr  *Manager
	spec rangeDownloadSpec
	task *Task

	finalPath   string
	partPath    string
	root        string
	rel         string
	relID       string
	trimmedRel  string
	trimmedID   string
	attemptFile string

	chunkSize             int64
	backoffScale          time.Duration
	minProgressResetBytes int64

	cleanURLs []string

	offset                int64
	totalSize             int64
	contentType           string
	activeURL             string
	urlIdx                int
	segRetries            int
	partialProgressResets int
	activeURLRetried      bool
	redirectBlockedCount  int
	fullResets            int
	lastErr               error
	lastRecoverableErr    error
	meta                  rangeAttemptMeta

	visitedCand  []bool
	visitedCount int
}

func (m *Manager) newRangeSession(spec rangeDownloadSpec, finalPath string, t *Task) *rangeSession {
	return &rangeSession{
		mgr:       m,
		spec:      spec,
		task:      t,
		finalPath: finalPath,
		totalSize: -1,
	}
}

func matchTaskFileIdentity(path, relID, trimmedID string) bool {
	fid := taskFileIdentity(path)
	return fid == relID || (trimmedID != "" && fid == trimmedID)
}

func isImmediateStopDownloadError(errKind string, err error) bool {
	return errKind == site.ErrKindRiskControl ||
		errKind == site.ErrKindRateLimited ||
		errKind == site.ErrKindAuthRequired ||
		errKind == site.ErrKindBlocked ||
		errKind == site.ErrKindSchemaChanged ||
		isStorageError(err)
}

func (s *rangeSession) prepareCandidates(urls []string) error {
	var cleanURLs []string
	var lastValidateErr error
	rejectedNodes := 0
	for _, u := range urls {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		if s.spec.validateURL != nil {
			if vErr := s.spec.validateURL(u); vErr != nil {
				lastValidateErr = vErr
				rejectedNodes++
				continue
			}
		}
		cleanURLs = append(cleanURLs, u)
	}
	cleanURLs = s.mgr.orderMediaURLsByHealth(s.spec.site, cleanURLs)
	if len(cleanURLs) == 0 {
		if rejectedNodes > 0 {
			if s.spec.allRejectedMsg != "" {
				s.meta.unavailableURLs = append([]string(nil), urls...)
				return &site.Error{
					Site:    s.spec.site,
					Kind:    site.ErrKindUnavailable,
					Message: s.spec.allRejectedMsg,
				}
			}
			if lastValidateErr != nil {
				return lastValidateErr
			}
		}
		return &site.Error{
			Site:    s.spec.site,
			Kind:    site.ErrKindUnavailable,
			Message: "下载地址列表为空",
		}
	}
	s.cleanURLs = cleanURLs
	s.visitedCand = make([]bool, len(cleanURLs))
	s.visitedCount = 0
	return nil
}

func (s *rangeSession) prepareDestination(ctx context.Context) (reused bool, reusedSize int64, reusedSHA string, err error) {
	root, rel := filepath.Dir(s.finalPath), filepath.Base(s.finalPath)
	if s.task.ItemDir != "" {
		root = s.task.ItemDir
		r, relErr := filepath.Rel(root, s.finalPath)
		if relErr != nil {
			return false, 0, "", relErr
		}
		rel = filepath.ToSlash(r)
	}
	if _, err := library.ResolveItemPath(root, rel); err != nil {
		return false, 0, "", err
	}
	if _, err := library.ResolveItemPath(root, rel+".part"); err != nil {
		return false, 0, "", err
	}
	if err := s.mgr.claimTaskFile(s.task, root, rel, s.finalPath); err != nil {
		return false, 0, "", err
	}
	if err := ctx.Err(); err != nil {
		return false, 0, "", err
	}

	s.root = root
	s.rel = rel
	s.relID = taskFileIdentity(rel)
	s.trimmedRel = taskRelativePath(s.task, trimStagingSuffixes(s.finalPath))
	s.trimmedID = taskFileIdentity(s.trimmedRel)

	// A nonempty file alone is not proof of completion. Reuse only a verified
	// checkpoint with its original length (and hash, when available).
	if s.spec.reuseVerified {
		if sz, sha, ok, hErr := s.findVerifiedReuse(); ok {
			return true, sz, sha, hErr
		}
	}

	if err := os.MkdirAll(filepath.Dir(s.finalPath), 0o700); err != nil {
		return false, 0, "", err
	}

	s.mgr.mu.Lock()
	chunkSize := s.mgr.chunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultRangeChunkSize
	}
	backoffScale := s.mgr.backoffScale
	if backoffScale <= 0 {
		backoffScale = time.Second
	}
	s.mgr.mu.Unlock()

	s.chunkSize = chunkSize
	s.backoffScale = backoffScale
	s.minProgressResetBytes = min(int64(minSegmentProgressResetBytes), max(chunkSize/4, int64(1)))
	s.partPath = s.finalPath + ".part"
	s.attemptFile = filepath.Base(s.finalPath)
	if s.spec.checkDisguised {
		s.attemptFile = s.trimmedRel
	}

	s.offset = 0
	if info, statErr := os.Stat(s.partPath); statErr == nil && !info.IsDir() {
		s.offset = info.Size()
	}

	// Only constrain knownTotal from persisted progress when resuming an existing
	// non-empty .part file on disk. A fresh download (offset == 0) must adopt the
	// server's authoritative total so fallback streams (e.g. Douyin OriginalURLs
	// falling back to transcoded VideoURLs) or pre-poisoned tasks auto-heal.
	s.totalSize = -1
	if s.offset > 0 {
		s.totalSize = s.findPersistedTotalSize()
	}
	if s.totalSize > 0 && s.offset > s.totalSize {
		if err := os.Truncate(s.partPath, 0); err != nil {
			return false, 0, "", err
		}
		s.offset = 0
		s.totalSize = -1
	}
	return false, 0, "", nil
}

func (s *rangeSession) findVerifiedReuse() (int64, string, bool, error) {
	for _, file := range s.task.Files {
		if taskFileIdentity(file.Path) == s.relID && file.TotalBytes > 0 && library.VerifyMediaFile(s.root, library.MediaFile{Path: s.rel, Bytes: file.TotalBytes, SHA256: file.SHA256}, true) {
			sha, sz, err := hashFileSHA256(s.finalPath)
			return sz, sha, true, err
		}
	}
	return 0, "", false, nil
}

func (s *rangeSession) findPersistedTotalSize() int64 {
	for _, file := range s.task.Files {
		if taskFileIdentity(file.Path) == s.relID && file.TotalBytes > 0 {
			return file.TotalBytes
		}
	}
	if s.trimmedID != "" && s.trimmedID != s.relID {
		for _, file := range s.task.Files {
			if taskFileIdentity(file.Path) == s.trimmedID && file.TotalBytes > 0 {
				return file.TotalBytes
			}
		}
	}
	return -1
}

func (s *rangeSession) markCandidateVisited(idx int) {
	slot := idx % len(s.cleanURLs)
	if !s.visitedCand[slot] {
		s.visitedCand[slot] = true
		s.visitedCount++
	}
}

func (s *rangeSession) resetVisited() {
	clear(s.visitedCand)
	s.visitedCount = 0
}

func (s *rangeSession) skipRedirectBlockedSinglePass() {
	for steps := 0; steps < len(s.cleanURLs) && s.visitedCount < len(s.cleanURLs) && len(s.meta.redirectBlockedHosts) > 0; steps++ {
		slot := s.urlIdx % len(s.cleanURLs)
		if s.visitedCand[slot] {
			s.urlIdx++
			continue
		}
		if !s.meta.redirectBlockedHosts.containsURL(s.cleanURLs[slot]) {
			break
		}
		s.markCandidateVisited(slot)
		s.urlIdx++
		s.redirectBlockedCount++
	}
}

func (s *rangeSession) skipRedirectBlockedRotation() {
	if len(s.meta.redirectBlockedHosts) == 0 {
		return
	}
	for skipped := 0; skipped < len(s.cleanURLs); skipped++ {
		if !s.meta.redirectBlockedHosts.containsURL(s.cleanURLs[s.urlIdx%len(s.cleanURLs)]) {
			break
		}
		s.urlIdx++
	}
}

func (s *rangeSession) syncTaskFilesProgress(downloaded, total int64) {
	for i := range s.task.Files {
		if matchTaskFileIdentity(s.task.Files[i].Path, s.relID, s.trimmedID) {
			s.task.Files[i].DownloadedBytes = downloaded
			if total > 0 {
				s.task.Files[i].TotalBytes = total
			}
		}
	}
}

func (s *rangeSession) resetPartialState() {
	s.offset = 0
	s.totalSize = -1
	s.contentType = ""
	s.activeURL = ""
	s.activeURLRetried = false
	s.partialProgressResets = 0
	s.resetVisited()
	s.task.TotalBytes = 0
	for i := range s.task.Files {
		if matchTaskFileIdentity(s.task.Files[i].Path, s.relID, s.trimmedID) {
			s.task.Files[i].DownloadedBytes = 0
			s.task.Files[i].TotalBytes = 0
		}
	}
}

func (s *rangeSession) selectCandidate() (slot int, targetURL string, endByte int64) {
	slot = s.urlIdx % len(s.cleanURLs)
	targetURL = s.cleanURLs[slot]
	endByte = s.offset + s.chunkSize - 1
	if s.totalSize > 0 && endByte >= s.totalSize {
		endByte = s.totalSize - 1
	}
	return slot, targetURL, endByte
}

func (s *rangeSession) handleSegmentSuccess(targetURL string, res segmentResult, ct string) bool {
	s.mgr.noteHealthyMediaHost(s.spec.site, targetURL)
	s.activeURL = targetURL
	if ct != "" {
		s.contentType = ct
	}
	s.offset = res.newOffset
	if res.totalSize > 0 {
		s.totalSize = res.totalSize
		s.task.TotalBytes = s.totalSize
	}
	s.syncTaskFilesProgress(s.offset, s.totalSize)
	s.segRetries = 0
	s.partialProgressResets = 0
	s.activeURLRetried = false
	s.redirectBlockedCount = 0
	s.lastRecoverableErr = nil
	s.resetVisited()
	return res.done || (s.totalSize > 0 && s.offset >= s.totalSize)
}

// handleRedirectBlocked records a per-candidate blocked redirect (e.g. a CDN
// mirror returning 302 to an off-allowlist third-party domain) and skips any
// remaining candidate URLs sharing that same origin host in this attempt
// without sleeping. Dial-time private/loopback IP blocks have
// redirectBlocked == false and stop immediately in runAttempt.
func (s *rangeSession) handleRedirectBlocked(
	currSlot int,
	targetURL string,
	res segmentResult,
	errKind string,
	httpStatus int,
	err error,
) (bool, error) {
	if httpStatus == 0 && res.redirectStatus > 0 {
		httpStatus = res.redirectStatus
	}
	s.markCandidateVisited(currSlot)
	s.segRetries++
	s.urlIdx++
	s.redirectBlockedCount++
	s.meta.failedHosts.addFailure(targetURL, res.finalHost)
	s.meta.redirectBlockedHosts.addURL(targetURL)
	s.mgr.noteFailedMediaHost(s.spec.site, targetURL, mediaHostRedirectBlockedTTL)
	s.mgr.recordAttemptHost(s.task, s.attemptFile, s.offset, targetURL, res.finalHost, s.segRetries, errKind, httpStatus)
	s.mgr.logDownloadAttemptFailure(s.spec.site, s.task, s.attemptFile, s.offset, targetURL, res.finalHost, s.segRetries, errKind, httpStatus, err)
	s.skipRedirectBlockedSinglePass()
	if s.visitedCount >= len(s.cleanURLs) {
		if s.lastRecoverableErr == nil && s.redirectBlockedCount >= len(s.cleanURLs) && s.spec.allRejectedMsg != "" {
			return true, &site.Error{
				Site:       s.spec.site,
				Kind:       site.ErrKindUnavailable,
				HTTPStatus: httpStatus,
				Message:    s.spec.allRejectedMsg,
				Err:        s.lastErr,
			}
		}
		if s.lastRecoverableErr != nil {
			return true, s.lastRecoverableErr
		}
		return true, &redirectBlockedError{err: s.lastErr}
	}
	return false, nil
}

// handleRepresentationReset cleanly resets .part to byte 0 when a rotated
// candidate (or stale on-disk .part) returns a valid 206 with a different
// total size or 416 because it serves a different representation (e.g. .jpeg ->
// .webp), without burning segRetries, sleeping, or poisoning its CDN cooldown.
// If the exact same active URL changed its own size mid-stream, it is treated
// as a faulty host and rotated away.
func (s *rangeSession) handleRepresentationReset(
	targetURL string,
	res segmentResult,
	httpStatus int,
	err error,
) (bool, error) {
	prevOffset := s.offset
	prevTotal := s.totalSize
	sameActiveURL := s.activeURL != "" && targetURL == s.activeURL
	s.resetPartialState()
	s.fullResets++
	s.segRetries = 0
	s.redirectBlockedCount = 0
	s.lastRecoverableErr = err
	if sameActiveURL {
		s.urlIdx++
		s.skipRedirectBlockedRotation()
		s.meta.failedHosts.addFailure(targetURL, res.finalHost)
		s.mgr.noteFailedMediaHost(s.spec.site, targetURL, mediaHostTransportFailedTTL)
		status := httpStatus
		if status == 0 {
			status = http.StatusPartialContent
		}
		s.mgr.recordAttemptHost(s.task, s.attemptFile, s.offset, targetURL, res.finalHost, s.fullResets, site.ErrKindNetwork, status)
		s.mgr.logDownloadAttemptFailure(s.spec.site, s.task, s.attemptFile, s.offset, targetURL, res.finalHost, s.fullResets, site.ErrKindNetwork, status, err)
	} else {
		resetHost := strings.ToLower(strings.TrimSpace(res.finalHost))
		if resetHost == "" {
			resetHost = canonicalMediaHostKey(targetURL)
		}
		if resetHost == "" {
			resetHost = "-"
		}
		siteLabel := strings.TrimSpace(string(s.spec.site))
		if siteLabel == "" {
			siteLabel = "-"
		}
		s.mgr.logf("INFO", "download representation reset: site=%s task=%s file=%s host=%s old_total=%d new_total=%d offset=%d reset=%d",
			siteLabel, taskLogID(s.task), s.attemptFile, resetHost, prevTotal, res.totalSize, prevOffset, s.fullResets)
	}
	if s.fullResets >= 5 {
		return true, &networkPauseError{
			message: "已暂停（网络）：候选文件大小变化且重试已达上限",
			err:     s.lastErr,
		}
	}
	return false, nil
}

// handleTruncatedToZero handles a subsequent segment returning 200 OK instead
// of 206 or 416 on the active URL: reset partial state, rotate URL, and count
// towards the 5-reset limit.
func (s *rangeSession) handleTruncatedToZero(
	targetURL string,
	res segmentResult,
	httpStatus int,
	err error,
) (bool, error) {
	s.resetPartialState()
	s.fullResets++
	s.segRetries = 0
	s.redirectBlockedCount = 0
	s.urlIdx++
	s.skipRedirectBlockedRotation()
	s.lastRecoverableErr = err
	s.meta.failedHosts.addFailure(targetURL, res.finalHost)
	s.mgr.noteFailedMediaHost(s.spec.site, targetURL, mediaHostTransportFailedTTL)
	status := httpStatus
	if status == 0 {
		status = http.StatusOK
	}
	s.mgr.recordAttemptHost(s.task, s.attemptFile, s.offset, targetURL, res.finalHost, s.fullResets, site.ErrKindNetwork, status)
	s.mgr.logDownloadAttemptFailure(s.spec.site, s.task, s.attemptFile, s.offset, targetURL, res.finalHost, s.fullResets, site.ErrKindNetwork, status, err)
	if s.fullResets >= 5 {
		return true, &networkPauseError{
			message: "已暂停（网络）：节点不支持分段续传且重试已达上限",
			err:     s.lastErr,
		}
	}
	return false, nil
}

// handleExpiredCandidate rotates through remaining candidate URLs once without
// sleeping on expired/forbidden responses (403, 404, 410).
func (s *rangeSession) handleExpiredCandidate(
	currSlot int,
	targetURL string,
	res segmentResult,
	errKind string,
	httpStatus int,
	err error,
) (bool, error) {
	s.markCandidateVisited(currSlot)
	s.segRetries++
	s.urlIdx++
	s.lastRecoverableErr = err
	s.meta.failedHosts.addFailure(targetURL, res.finalHost)
	if errKind == site.ErrKindUnavailable {
		s.meta.unavailableURLs = append(s.meta.unavailableURLs, targetURL)
	}
	s.mgr.recordAttemptHost(s.task, s.attemptFile, s.offset, targetURL, res.finalHost, s.segRetries, errKind, httpStatus)
	s.mgr.logDownloadAttemptFailure(s.spec.site, s.task, s.attemptFile, s.offset, targetURL, res.finalHost, s.segRetries, errKind, httpStatus, err)
	s.skipRedirectBlockedSinglePass()
	if s.visitedCount >= len(s.cleanURLs) {
		return true, s.lastErr
	}
	return false, nil
}

// handleTransportError handles premature EOF, timeouts, resets, and 5xx errors:
// keeps written bytes, retries the active representation once before rotating
// across candidates when offset > 0, resets segRetries on meaningful forward
// progress (>= minProgressResetBytes, capped at maxPartialProgressResets), and
// bounds zero-progress/trickle retries to 5 with exponential backoff.
func (s *rangeSession) handleTransportError(
	ctx context.Context,
	currSlot int,
	targetURL string,
	res segmentResult,
	ct string,
	errKind string,
	httpStatus int,
	err error,
) (bool, error) {
	progressBytes := res.newOffset - s.offset
	wroteProgress := progressBytes > 0
	s.offset = res.newOffset
	if res.totalSize > 0 {
		s.totalSize = res.totalSize
	}
	partialCapReached := s.partialProgressResets >= maxPartialProgressResets
	meaningfulProgress := progressBytes >= s.minProgressResetBytes && !partialCapReached
	if wroteProgress {
		s.activeURL = targetURL
		if ct != "" {
			s.contentType = ct
		}
		if !partialCapReached {
			s.activeURLRetried = false
		}
		s.syncTaskFilesProgress(s.offset, s.totalSize)
	}
	var logAttempt int
	var backoffUnits int64
	if meaningfulProgress {
		s.segRetries = 0
		s.partialProgressResets++
		logAttempt = 1
		backoffUnits = 1
	} else {
		s.segRetries++
		logAttempt = s.segRetries
		backoffUnits = int64(1 << (s.segRetries - 1))
		if backoffUnits > 16 {
			backoffUnits = 16
		}
	}
	retrySameURL := !partialCapReached && s.offset > 0 && !s.activeURLRetried && len(s.cleanURLs) > 1 && ((s.activeURL != "" && targetURL == s.activeURL) || (s.activeURL == "" && s.urlIdx == 0))
	if retrySameURL {
		s.activeURLRetried = true
	} else if meaningfulProgress && len(s.cleanURLs) == 1 {
		// Sole candidate URL is actively making forward progress: keep retrying it
		// without placing it in host cooldown.
	} else {
		s.markCandidateVisited(currSlot)
		s.urlIdx++
		s.skipRedirectBlockedRotation()
		s.meta.failedHosts.addFailure(targetURL, res.finalHost)
		s.mgr.noteFailedMediaHost(s.spec.site, targetURL, mediaHostTransportFailedTTL)
	}
	s.lastRecoverableErr = err
	s.mgr.recordAttemptHost(s.task, s.attemptFile, s.offset, targetURL, res.finalHost, logAttempt, errKind, httpStatus)
	s.mgr.logDownloadAttemptFailure(s.spec.site, s.task, s.attemptFile, s.offset, targetURL, res.finalHost, logAttempt, errKind, httpStatus, err)
	if s.segRetries >= 5 {
		s.meta.failedHosts.addFailure(targetURL, res.finalHost)
		s.mgr.noteFailedMediaHost(s.spec.site, targetURL, mediaHostTransportFailedTTL)
		return true, &networkPauseError{
			message: "已暂停（网络）：分段重试已达上限",
			err:     s.lastErr,
		}
	}

	// Exponential backoff: 1, 2, 4, 8, 16 units (1 unit on meaningful forward progress)
	sleepDur := time.Duration(backoffUnits) * s.backoffScale
	sleepDur = time.Duration(float64(sleepDur) * (0.8 + 0.4*jitterrand.Float64()))
	select {
	case <-ctx.Done():
		return true, ctx.Err()
	case <-time.After(sleepDur):
	}
	return false, nil
}

// refreshCandidates evaluates whether a failed initial attempt qualifies for a
// single URL refresh (expired 403/404/410, all redirect-blocked, or 0-byte
// dead-mirror network failure), invokes refreshURLs, deduplicates already-tried
// unavailable resources and failed/blocked hosts, and returns the ordered
// candidate URLs for the retry attempt.
func (s *rangeSession) refreshCandidates(
	ctx context.Context,
	initialURLs []string,
	offset int64,
	attemptErr error,
	refreshURLs func() ([]string, error),
) ([]string, bool, error) {
	if refreshURLs == nil || ctx.Err() != nil || IsHLSPlaylistStreamError(attemptErr) {
		return nil, false, attemptErr
	}
	isUnavailable := site.IsKind(attemptErr, site.ErrKindUnavailable)
	isExpired := site.IsKind(attemptErr, site.ErrKindForbidden) || isUnavailable
	isZeroByteNet := isZeroByteNetworkRetryExhausted(offset, attemptErr, s.meta.failedHosts)
	var redirErr *redirectBlockedError
	isRedirectBlocked := (isUnavailable && isRedirectBlockedUnavailable(attemptErr)) || errors.As(attemptErr, &redirErr)
	// Refresh at most once when URLs expired (403, 404, 410), all CDN
	// candidates redirected off-allowlist, or all initial CDN mirrors
	// failed with network errors at 0 bytes (dead-mirror recovery).
	if !isExpired && !isZeroByteNet && !isRedirectBlocked {
		return nil, false, attemptErr
	}
	freshURLs, rErr := refreshURLs()
	if rErr != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		if isSiteStopError(rErr) || isStorageError(rErr) || (isExpired && site.IsKind(rErr, site.ErrKindUnavailable)) {
			return nil, false, rErr
		}
		return nil, false, attemptErr
	}
	if len(freshURLs) == 0 {
		return nil, false, attemptErr
	}
	// Skip redundant second downloadRange when refresh returned only URLs
	// that already failed (e.g. identical 0-byte network URLs, re-signed
	// 404/410 URLs pointing to the same canonical media resource, or freshly
	// signed URLs targeting the exact same dead/redirect-blocked hosts).
	// Filter only against candidates that actually returned ErrKindUnavailable
	// so a preceding 403/5xx primary URL still retries with its fresh signature.
	if isZeroByteNet && allURLsAlreadyTried(freshURLs, initialURLs) {
		return nil, false, attemptErr
	}
	if isUnavailable && !isRedirectBlocked {
		freshURLs = filterUntriedUnavailableURLs(freshURLs, s.meta.unavailableURLs, s.spec.resourceKey)
		if len(freshURLs) == 0 {
			return nil, false, attemptErr
		}
	} else if !isRedirectBlocked && len(s.meta.unavailableURLs) > 0 {
		if filtered := filterUntriedUnavailableURLs(freshURLs, s.meta.unavailableURLs, s.spec.resourceKey); len(filtered) > 0 {
			freshURLs = filtered
		}
	}
	if (isZeroByteNet || isRedirectBlocked) && allValidURLsOnFailedHosts(freshURLs, s.meta.failedHosts, s.spec.validateURL) {
		return nil, false, attemptErr
	}
	candidates := excludeRedirectBlockedHosts(freshURLs, s.meta.redirectBlockedHosts, s.spec.validateURL)
	ordered := deprioritizeFailedHosts(candidates, s.meta.failedHosts)
	return ordered, true, nil
}

func (s *rangeSession) finalize() (int64, string, string, rangeAttemptMeta, error) {
	shaHex, actualSize, err := hashFileSHA256(s.partPath)
	if err != nil {
		return s.offset, "", "", s.meta, err
	}
	if s.totalSize > 0 && actualSize != s.totalSize {
		return actualSize, "", "", s.meta, &site.Error{
			Site:    s.spec.site,
			Kind:    site.ErrKindNetwork,
			Message: fmt.Sprintf("文件大小校验不一致: 实际 %d != 预期 %d", actualSize, s.totalSize),
		}
	}
	if err := os.Rename(s.partPath, s.finalPath); err != nil {
		return actualSize, "", "", s.meta, err
	}
	for i := range s.task.Files {
		if taskFileIdentity(s.task.Files[i].Path) == s.relID {
			s.task.Files[i].DownloadedBytes, s.task.Files[i].TotalBytes = actualSize, actualSize
			s.task.Files[i].SHA256 = shaHex
			if s.spec.updateFinalRow {
				s.task.Files[i].Status = "completed"
			}
		}
	}
	if s.spec.updateFinalRow || s.spec.reuseVerified {
		s.mgr.persistTaskProgress(*s.task)
	}
	return actualSize, shaHex, s.contentType, s.meta, nil
}

func (s *rangeSession) runAttempt(
	ctx context.Context,
	urls []string,
) (int64, string, string, rangeAttemptMeta, error) {
	if err := s.prepareCandidates(urls); err != nil {
		return 0, "", "", s.meta, err
	}
	reused, reusedSize, reusedSHA, err := s.prepareDestination(ctx)
	if reused {
		return reusedSize, reusedSHA, "", rangeAttemptMeta{}, err
	}
	if err != nil {
		return 0, "", "", rangeAttemptMeta{}, err
	}

	for {
		if ctx.Err() != nil {
			return s.offset, "", "", s.meta, ctx.Err()
		}
		if s.totalSize > 0 && s.offset == s.totalSize {
			break
		}

		currSlot, targetURL, endByte := s.selectCandidate()
		res, ct, err := s.mgr.fetchRangeSegment(ctx, s.spec, targetURL, s.partPath, s.relID, s.trimmedID, s.offset, endByte, s.totalSize, s.task)
		if err == nil {
			if s.handleSegmentSuccess(targetURL, res, ct) {
				break
			}
			continue
		}

		s.lastErr = err
		errKind := classifyDownloadError(err)
		httpStatus := 0
		var se *site.Error
		if errors.As(err, &se) {
			httpStatus = se.HTTPStatus
		}

		if res.redirectBlocked {
			if done, retErr := s.handleRedirectBlocked(currSlot, targetURL, res, errKind, httpStatus, err); done {
				return s.offset, "", "", s.meta, retErr
			}
			continue
		}
		if isImmediateStopDownloadError(errKind, err) {
			s.mgr.recordAttemptHost(s.task, s.attemptFile, s.offset, targetURL, res.finalHost, s.segRetries+1, errKind, httpStatus)
			s.mgr.logDownloadAttemptFailure(s.spec.site, s.task, s.attemptFile, s.offset, targetURL, res.finalHost, s.segRetries+1, errKind, httpStatus, err)
			return s.offset, "", "", s.meta, err
		}
		if res.representationMismatch || (res.rangeNotSatisfiable && (s.activeURL == "" || targetURL != s.activeURL)) {
			if done, retErr := s.handleRepresentationReset(targetURL, res, httpStatus, err); done {
				return s.offset, "", "", s.meta, retErr
			}
			continue
		}
		if res.truncatedToZero {
			if done, retErr := s.handleTruncatedToZero(targetURL, res, httpStatus, err); done {
				return s.offset, "", "", s.meta, retErr
			}
			continue
		}
		if errKind == site.ErrKindForbidden || errKind == site.ErrKindUnavailable {
			if done, retErr := s.handleExpiredCandidate(currSlot, targetURL, res, errKind, httpStatus, err); done {
				return s.offset, "", "", s.meta, retErr
			}
			continue
		}
		if done, retErr := s.handleTransportError(ctx, currSlot, targetURL, res, ct, errKind, httpStatus, err); done {
			return s.offset, "", "", s.meta, retErr
		}
	}

	return s.finalize()
}

type segmentPlan struct {
	rawCT                 string
	isImage               bool
	sniffOctetStreamImage bool
	expectedSegLen        int64
	totalSize             int64
	doneAfterThis         bool
	openFlags             int
	seekToOffset          bool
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

	safeEndpoint := site.SanitizeEndpoint(targetURL)
	resp, host, errRes, err := doSegmentRequest(ctx, spec, targetURL, safeEndpoint, offset, endByte)
	finalHost = host
	if err != nil {
		return errRes, "", err
	}
	defer resp.Body.Close()

	plan, errRes, err := validateSegmentResponse(spec, resp, safeEndpoint, partPath, relID, trimmedID, offset, endByte, knownTotal, t)
	if err != nil {
		return errRes, plan.rawCT, err
	}

	res, err := m.writeSegmentBody(spec, resp, plan, safeEndpoint, partPath, relID, trimmedID, offset, t)
	return res, plan.rawCT, err
}

func doSegmentRequest(
	ctx context.Context,
	spec rangeDownloadSpec,
	targetURL string,
	safeEndpoint string,
	offset int64,
	endByte int64,
) (*http.Response, string, segmentResult, error) {
	if spec.validateURL != nil {
		if err := spec.validateURL(targetURL); err != nil {
			return nil, "", segmentResult{newOffset: offset}, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, "", segmentResult{newOffset: offset}, &site.Error{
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

	var finalHost string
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
			return nil, finalHost, segmentResult{
				newOffset:       offset,
				finalHost:       finalHost,
				redirectBlocked: isRedirectResp && se.Kind == site.ErrKindBlocked,
				redirectStatus:  redirectStatus,
			}, se
		}
		return nil, finalHost, segmentResult{newOffset: offset, finalHost: finalHost}, &site.Error{
			Site:     spec.site,
			Kind:     site.ErrKindNetwork,
			Endpoint: safeEndpoint,
			Message:  "媒体下载连接失败",
			Err:      site.UnwrapURLError(err),
		}
	}
	return resp, finalHost, segmentResult{}, nil
}

func resolveTaskFileRole(t *Task, specRole, relID, trimmedID string) string {
	if specRole != "" {
		return specRole
	}
	for _, file := range t.Files {
		if matchTaskFileIdentity(file.Path, relID, trimmedID) && file.Role != "" {
			return file.Role
		}
	}
	return ""
}

func validateImageContentType(siteID site.ID, rawCT string) (sniffOctet bool, err error) {
	mediaType, _, parseErr := mime.ParseMediaType(rawCT)
	if parseErr != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(rawCT, ";", 2)[0]))
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	switch {
	case strings.HasPrefix(mediaType, "image/"):
		return false, nil
	case mediaType == "application/octet-stream":
		return true, nil
	default:
		return false, &site.Error{
			Site:    siteID,
			Kind:    site.ErrKindSchemaChanged,
			Message: "图片响应不是 image/*",
		}
	}
}

func validateSegmentResponse(
	spec rangeDownloadSpec,
	resp *http.Response,
	safeEndpoint string,
	partPath string,
	relID string,
	trimmedID string,
	offset int64,
	endByte int64,
	knownTotal int64,
	t *Task,
) (segmentPlan, segmentResult, error) {
	// Handle 416 Range Not Satisfiable when offset > 0 by truncating .part and restarting.
	if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && offset > 0 {
		if tErr := os.Truncate(partPath, 0); tErr != nil && !os.IsNotExist(tErr) {
			return segmentPlan{}, segmentResult{newOffset: offset}, tErr
		}
		return segmentPlan{}, segmentResult{newOffset: 0, truncatedToZero: true, rangeNotSatisfiable: true}, &site.Error{
			Site:       spec.site,
			Kind:       site.ErrKindNetwork,
			HTTPStatus: resp.StatusCode,
			Endpoint:   safeEndpoint,
			Message:    "Range 416，重置分段文件",
		}
	}
	if resp.StatusCode >= 400 {
		return segmentPlan{}, segmentResult{newOffset: offset}, mapMediaHTTPStatus(spec.site, resp.StatusCode, safeEndpoint)
	}

	rawCT := strings.TrimSpace(resp.Header.Get("Content-Type"))
	role := resolveTaskFileRole(t, spec.role, relID, trimmedID)
	isImage := role == "image" || role == "cover" || role == "image_nowm"
	plan := segmentPlan{
		rawCT:          rawCT,
		isImage:        isImage,
		expectedSegLen: -1,
		totalSize:      knownTotal,
		openFlags:      os.O_CREATE | os.O_WRONLY,
	}

	if spec.checkDisguised {
		if err := rejectDisguisedMediaContentType(spec.site, rawCT, role, resp.StatusCode); err != nil {
			return plan, segmentResult{newOffset: offset}, err
		}
	} else if isImage {
		sniff, err := validateImageContentType(spec.site, rawCT)
		if err != nil {
			return plan, segmentResult{newOffset: offset}, err
		}
		plan.sniffOctetStreamImage = sniff
	}

	switch resp.StatusCode {
	case http.StatusPartialContent:
		cr := strings.TrimSpace(resp.Header.Get("Content-Range"))
		if cr == "" {
			return plan, segmentResult{newOffset: offset}, &site.Error{Site: spec.site, Kind: site.ErrKindNetwork, Message: "206 响应缺少 Content-Range"}
		}
		start, end, total, ok := parseContentRange(cr)
		if !ok || start != offset || end < start || end > endByte || total <= end {
			return plan, segmentResult{newOffset: offset}, &site.Error{
				Site:    spec.site,
				Kind:    site.ErrKindNetwork,
				Message: fmt.Sprintf("Content-Range 校验失败: %q (offset=%d, knownTotal=%d)", cr, offset, knownTotal),
			}
		}
		plan.expectedSegLen = end - start + 1
		if resp.ContentLength >= 0 && resp.ContentLength != plan.expectedSegLen {
			return plan, segmentResult{newOffset: offset}, &site.Error{Site: spec.site, Kind: site.ErrKindNetwork, Message: "分段 Content-Length 与区间长度不一致"}
		}
		if isImage && total > MaxImageFileBytes {
			return plan, segmentResult{newOffset: offset}, &site.Error{
				Site:    spec.site,
				Kind:    site.ErrKindSchemaChanged,
				Message: "图片超过 128 MiB",
			}
		}
		if knownTotal > 0 && total != knownTotal {
			if offset > 0 {
				if tErr := os.Truncate(partPath, 0); tErr != nil && !os.IsNotExist(tErr) {
					return plan, segmentResult{newOffset: offset}, tErr
				}
				return plan, segmentResult{newOffset: 0, totalSize: total, representationMismatch: true}, &site.Error{
					Site:       spec.site,
					Kind:       site.ErrKindNetwork,
					HTTPStatus: http.StatusPartialContent,
					Message:    fmt.Sprintf("候选文件总大小不一致 (%d != %d)，已重置断点从头下载", total, knownTotal),
				}
			}
			return plan, segmentResult{newOffset: offset}, &site.Error{
				Site:    spec.site,
				Kind:    site.ErrKindNetwork,
				Message: fmt.Sprintf("Content-Range 校验失败: %q (offset=%d, knownTotal=%d)", cr, offset, knownTotal),
			}
		}
		if total > 0 {
			plan.totalSize = total
		}
		if plan.totalSize > 0 && end+1 >= plan.totalSize {
			plan.doneAfterThis = true
		}
		plan.seekToOffset = true

	case http.StatusOK:
		if offset > 0 {
			// Subsequent segment returned 200 OK instead of 206: truncate .part, rotate node, and retry from 0 (data-and-cache.md §2.4).
			_ = os.Remove(partPath)
			return plan, segmentResult{newOffset: 0, truncatedToZero: true}, &site.Error{
				Site:       spec.site,
				Kind:       site.ErrKindNetwork,
				HTTPStatus: http.StatusOK,
				Message:    "节点未返回 206 Partial Content，已截断从头重试",
			}
		}
		if resp.ContentLength <= 0 {
			return plan, segmentResult{newOffset: offset}, &site.Error{Site: spec.site, Kind: site.ErrKindNetwork, Message: "完整响应缺少有效的 Content-Length"}
		}
		plan.expectedSegLen = resp.ContentLength
		plan.totalSize = resp.ContentLength
		plan.doneAfterThis = true
		plan.openFlags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC

	default:
		return plan, segmentResult{newOffset: offset}, mapMediaHTTPStatus(spec.site, resp.StatusCode, safeEndpoint)
	}

	// Reject oversized images before opening or truncating .part on disk.
	if isImage && plan.totalSize > MaxImageFileBytes {
		return plan, segmentResult{newOffset: offset}, &site.Error{
			Site:    spec.site,
			Kind:    site.ErrKindSchemaChanged,
			Message: "图片超过 128 MiB",
		}
	}
	return plan, segmentResult{}, nil
}

func checkDisguisedSegmentHead(head []byte, spec rangeDownloadSpec, isImage bool, statusCode int) error {
	if !isImage && looksLikeHLSPlaylistBody(head) {
		return newHLSPlaylistStreamError(spec.site, statusCode, "EXTM3U")
	}
	if looksLikeDisguisedTextBody(head) {
		return &site.Error{
			Site:       spec.site,
			Kind:       site.ErrKindSchemaChanged,
			HTTPStatus: statusCode,
			Message:    "媒体响应正文为 HTML 或 JSON 文本，已拒绝写入",
		}
	}
	return nil
}

func checkOctetImageMagic(head []byte, siteID site.ID, statusCode int) error {
	if _, ok := site.SniffImageMagicBytes(head); !ok {
		return &site.Error{
			Site:       siteID,
			Kind:       site.ErrKindSchemaChanged,
			HTTPStatus: statusCode,
			Message:    "octet-stream 图片响应未通过文件头魔数校验",
		}
	}
	return nil
}

func (m *Manager) writeSegmentBody(
	spec rangeDownloadSpec,
	resp *http.Response,
	plan segmentPlan,
	safeEndpoint string,
	partPath string,
	relID string,
	trimmedID string,
	offset int64,
	t *Task,
) (segmentResult, error) {
	f, err := os.OpenFile(partPath, plan.openFlags, 0o600)
	if err != nil {
		return segmentResult{newOffset: offset}, err
	}
	if plan.seekToOffset {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			return segmentResult{newOffset: offset}, err
		}
	}

	wrapped := resp.Body
	if spec.wrapBody != nil {
		wrapped = spec.wrapBody(resp.Body)
	}
	defer wrapped.Close()
	reader := io.LimitReader(wrapped, plan.expectedSegLen+1)

	buf := make([]byte, 64*1024)
	var segWritten int64
	written := offset
	checkedHead := !spec.checkDisguised || offset > 0
	var octetHead []byte
	octetSniffPending := plan.sniffOctetStreamImage && offset < 12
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
	if plan.totalSize > 0 {
		t.TotalBytes = plan.totalSize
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
				if hErr := checkDisguisedSegmentHead(buf[:nr], spec, plan.isImage, resp.StatusCode); hErr != nil {
					_ = f.Close()
					_ = os.Remove(partPath)
					return segmentResult{newOffset: 0}, hErr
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
					if mErr := checkOctetImageMagic(octetHead, spec.site, resp.StatusCode); mErr != nil {
						_ = f.Close()
						_ = os.Remove(partPath)
						return segmentResult{newOffset: 0}, mErr
					}
				}
			}
			if segWritten+int64(nr) > plan.expectedSegLen {
				_ = f.Close()
				if tErr := os.Truncate(partPath, offset); tErr != nil {
					return segmentResult{newOffset: offset}, tErr
				}
				return segmentResult{newOffset: offset, totalSize: plan.totalSize}, &site.Error{Site: spec.site, Kind: site.ErrKindNetwork, Message: "分段正文超出声明区间"}
			}
			nw, wErr := f.Write(buf[:nr])
			if wErr != nil {
				_ = f.Close()
				return segmentResult{newOffset: written, totalSize: plan.totalSize}, wErr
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
				if matchTaskFileIdentity(t.Files[i].Path, relID, trimmedID) {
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
					if mErr := checkOctetImageMagic(octetHead, spec.site, resp.StatusCode); mErr != nil {
						_ = f.Close()
						_ = os.Remove(partPath)
						return segmentResult{newOffset: 0}, mErr
					}
				}
				break
			}
			_ = f.Sync()
			_ = f.Close()
			return segmentResult{newOffset: written, totalSize: plan.totalSize}, &site.Error{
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
		return segmentResult{newOffset: written, totalSize: plan.totalSize}, err
	}
	if err := f.Close(); err != nil {
		return segmentResult{newOffset: written, totalSize: plan.totalSize}, err
	}

	if plan.expectedSegLen >= 0 && segWritten != plan.expectedSegLen {
		return segmentResult{newOffset: written, totalSize: plan.totalSize}, &site.Error{
			Site:     spec.site,
			Kind:     site.ErrKindNetwork,
			Endpoint: safeEndpoint,
			Message:  fmt.Sprintf("分段字节未读满: 实读 %d < 预期 %d", segWritten, plan.expectedSegLen),
		}
	}

	return segmentResult{
		newOffset: written,
		totalSize: plan.totalSize,
		done:      plan.doneAfterThis,
	}, nil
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
