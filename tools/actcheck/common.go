package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/sitecheck"
	"github.com/chialecode/trace/internal/storage"
	"github.com/chialecode/trace/tools/internal/build"
)

const defaultRangeMaxReadCap int64 = (24 << 20) + 1024

var errSkip = errors.New("skipped")

var reRedactURL = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"'<>` + "`" + `]+`)

type step struct {
	Name     string         `json:"name"`
	OK       bool           `json:"ok"`
	Skipped  bool           `json:"skipped,omitempty"`
	ErrKind  string         `json:"errorKind,omitempty"`
	Error    string         `json:"error,omitempty"`
	Facts    map[string]any `json:"facts,omitempty"`
	Duration int64          `json:"durationMs"`
}

type receipt struct {
	Act          string          `json:"act"`
	Commit       string          `json:"commit,omitempty"`
	StartedAt    string          `json:"startedAt"`
	FinishedAt   string          `json:"finishedAt"`
	Passed       bool            `json:"passed"`
	StoppedBy    string          `json:"stoppedBy,omitempty"`
	Steps        []step          `json:"steps"`
	APIUsage     sitecheck.Usage `json:"apiUsage"`
	VODMedia     mediaUsage      `json:"vodMedia"`
	LiveMedia    mediaUsage      `json:"liveMedia"`
	StatusCounts map[string]int  `json:"httpStatusCounts"`
	Limits       map[string]any  `json:"limits"`
	Notes        []string        `json:"notes,omitempty"`
}

type mediaUsage struct {
	Requests int   `json:"requests"`
	Bytes    int64 `json:"bytes"`
}

type mediaBudget struct {
	name        string
	maxRequests int
	maxBytes    int64
	requests    atomic.Int64
	bytes       atomic.Int64
}

func (b *mediaBudget) acquire() error {
	if b == nil {
		return fmt.Errorf("%w: media requests are not authorized", sitecheck.ErrQuotaExceeded)
	}
	if n := b.requests.Add(1); int(n) > b.maxRequests {
		b.requests.Add(-1)
		return fmt.Errorf("%w: %s requests %d", sitecheck.ErrQuotaExceeded, b.name, b.maxRequests)
	}
	return nil
}

type countingBody struct {
	io.ReadCloser
	budget *mediaBudget
}

func (c countingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if total := c.budget.bytes.Add(int64(n)); total > c.budget.maxBytes {
		return n, fmt.Errorf("%w: %s bytes over %d", sitecheck.ErrQuotaExceeded, c.budget.name, c.budget.maxBytes)
	}
	return n, err
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// checkAPICategoryAllowed enforces a fail-closed per-ACT category allowlist before
// gate.AcquireAPI is called, because sitecheck.Gate treats missing or <=0 entries
// in MaxByCategory as uncapped.
func checkAPICategoryAllowed(limits map[string]int, cat string) error {
	if limits[cat] <= 0 {
		return fmt.Errorf("%w: category %s is not authorized", sitecheck.ErrQuotaExceeded, cat)
	}
	return nil
}

// checker wraps an http.RoundTripper with stop-latch enforcement, a fail-closed
// API category allowlist, a persistent sitecheck.Gate ledger, and media request/byte
// budgets for real-site ACT probes.
type checker struct {
	gate         *sitecheck.Gate
	apiLimits    map[string]int
	classify     func(*http.Request) (category string, media bool)
	stopOnStatus map[int]string
	vod, live    *mediaBudget
	liveMode     atomic.Bool
	mu           sync.Mutex
	statuses     map[string]int
	stopped      string
	playlists    []map[string]any
	mediaKinds   []string
}

func (c *checker) stopReason() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopped
}

func (c *checker) tripStop(reason string) {
	if reason == "" {
		return
	}
	c.mu.Lock()
	if c.stopped == "" {
		c.stopped = reason
	}
	c.mu.Unlock()
}

// notePlaylist keeps only the playlist's structure: tag names and counts,
// whether entries are relative, and file extensions. No URI or token text.
func (c *checker) notePlaylist(status int, contentType string, raw []byte) {
	summary := parseHLSPlaylistSummary(status, contentType, raw, true)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.playlists) < 3 {
		c.playlists = append(c.playlists, summary)
	}
}

func (c *checker) playlistSummaries() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return map[string]any{"firstPlaylists": c.playlists, "mediaSequence": c.mediaKinds}
}

func (c *checker) wrap(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return roundTrip(func(r *http.Request) (*http.Response, error) {
		if s := c.stopReason(); s != "" {
			return nil, errors.New("site check stopped: " + s)
		}
		if c.classify == nil {
			return nil, fmt.Errorf("%w: request classifier is not configured", sitecheck.ErrQuotaExceeded)
		}
		cat, media := c.classify(r)
		budget := c.vod
		if media {
			if c.liveMode.Load() {
				budget = c.live
			}
			if err := budget.acquire(); err != nil {
				return nil, err
			}
		} else if err := checkAPICategoryAllowed(c.apiLimits, cat); err != nil {
			return nil, err
		} else if c.gate == nil {
			return nil, fmt.Errorf("%w: quota gate is not configured", sitecheck.ErrQuotaExceeded)
		} else if err := c.gate.AcquireAPI(cat); err != nil {
			return nil, err
		}
		resp, err := base.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.statuses == nil {
			c.statuses = make(map[string]int)
		}
		c.statuses[fmt.Sprintf("%s:%d", map[bool]string{true: "media", false: cat}[media], resp.StatusCode)]++
		c.mu.Unlock()
		if c.stopOnStatus != nil {
			if reason := c.stopOnStatus[resp.StatusCode]; reason != "" {
				c.tripStop(reason)
			}
		} else if resp.StatusCode == http.StatusPreconditionFailed {
			c.tripStop("http_412")
		}
		if media {
			resp.Body = countingBody{ReadCloser: resp.Body, budget: budget}
			if strings.HasSuffix(strings.ToLower(r.URL.Path), ".m3u8") {
				raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				_ = resp.Body.Close()
				c.notePlaylist(resp.StatusCode, resp.Header.Get("Content-Type"), raw)
				resp.Body = io.NopCloser(strings.NewReader(string(raw)))
				if err != nil {
					return nil, err
				}
			} else {
				c.mu.Lock()
				c.mediaKinds = append(c.mediaKinds, fmt.Sprintf("%s:%d", strings.ToLower(filepath.Ext(r.URL.Path)), resp.StatusCode))
				c.mu.Unlock()
			}
		}
		return resp, nil
	})
}

// stepRunner executes sequential check steps with unified stop-checking, panic
// recovery, error classification, error redaction, and step recording.
type stepRunner struct {
	steps       *[]step
	stopReason  func() string
	tripStop    func(reason string)
	classifyErr func(error) string
	scrubErr    func(string) string
	stopOnKinds map[string]bool
}

func (r *stepRunner) run(name string, fn func(facts map[string]any) error) bool {
	if stopped := r.stopReason(); stopped != "" {
		*r.steps = append(*r.steps, step{
			Name:    name,
			Skipped: true,
			Error:   "stopped earlier: " + stopped,
		})
		return false
	}
	facts := make(map[string]any)
	start := time.Now()
	err := func() (outErr error) {
		defer func() {
			if rec := recover(); rec != nil {
				outErr = fmt.Errorf("step panicked: %v", rec)
			}
		}()
		return fn(facts)
	}()
	st := step{
		Name:     name,
		OK:       err == nil,
		Facts:    facts,
		Duration: time.Since(start).Milliseconds(),
	}
	if errors.Is(err, errSkip) {
		st.OK = true
		st.Skipped = true
	} else if err != nil {
		if r.classifyErr != nil {
			st.ErrKind = r.classifyErr(err)
		}
		if errors.Is(err, sitecheck.ErrQuotaExceeded) {
			st.ErrKind = "quota"
		}
		if r.scrubErr != nil {
			st.Error = r.scrubErr(err.Error())
		} else {
			st.Error = redactURLs(err.Error())
		}
		if r.stopOnKinds[st.ErrKind] && r.tripStop != nil {
			r.tripStop(st.ErrKind)
		}
	}
	if len(st.Facts) == 0 {
		st.Facts = nil
	}
	*r.steps = append(*r.steps, st)
	return st.OK
}

// fetchRangeChunk sends one closed Range request and enforces HTTP 206 Partial
// Content whenever startByte > 0, preventing a misbehaving origin that ignores
// Range with HTTP 200 from corrupting resumed downloads or large-file tail probes.
func fetchRangeChunk(
	ctx context.Context,
	client *http.Client,
	spec site.MediaTransportSpec,
	mediaURL string,
	startByte int64,
	endByte int64,
	maxReadCap int64,
) ([]byte, int, int64, string, error) {
	if err := spec.ValidateURL(mediaURL); err != nil {
		return nil, 0, 0, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mediaURL, nil)
	if err != nil {
		return nil, 0, 0, "", err
	}
	spec.ApplyHeaders(req)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", startByte, endByte))

	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, 0, "", err
	}
	defer resp.Body.Close()

	if startByte > 0 {
		if resp.StatusCode != http.StatusPartialContent {
			return nil, resp.StatusCode, 0, resp.Header.Get("Content-Type"), fmt.Errorf("media range offset %d expected HTTP 206, got %d", startByte, resp.StatusCode)
		}
	} else if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, 0, resp.Header.Get("Content-Type"), fmt.Errorf("media HTTP %d", resp.StatusCode)
	}
	if maxReadCap <= 0 {
		maxReadCap = defaultRangeMaxReadCap
	}
	maxRead := (endByte - startByte + 1) + (1 << 20)
	if resp.StatusCode == http.StatusOK && maxRead < maxReadCap {
		maxRead = maxReadCap
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRead))
	if err != nil {
		return nil, resp.StatusCode, 0, resp.Header.Get("Content-Type"), err
	}

	totalSize := parseContentRangeTotal(resp.Header.Get("Content-Range"))
	if totalSize <= 0 && resp.ContentLength > 0 && resp.StatusCode == http.StatusOK {
		totalSize = resp.ContentLength
	}
	return data, resp.StatusCode, totalSize, resp.Header.Get("Content-Type"), nil
}

func parseContentRangeTotal(hdr string) int64 {
	// Format: "bytes 0-8388607/31457280"
	_, slashAfter, ok := strings.Cut(strings.TrimSpace(hdr), "/")
	if !ok {
		return 0
	}
	slashAfter = strings.TrimSpace(slashAfter)
	if slashAfter == "" || slashAfter == "*" {
		return 0
	}
	n, err := strconv.ParseInt(slashAfter, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// writeCleanReceipt marshals a receipt, runs sitecheck.ScanTextForSecrets and all
// extra safety checks before touching disk, and writes atomically via temp+rename.
func writeCleanReceipt(outPath string, rc any, extraChecks ...func(rawJSON string) error) error {
	rawJSON, err := json.MarshalIndent(rc, "", "  ")
	if err != nil {
		return err
	}
	text := string(rawJSON)
	if findings := sitecheck.ScanTextForSecrets(text); len(findings) > 0 {
		return fmt.Errorf("receipt failed secret scan: %s", findings[0])
	}
	for _, check := range extraChecks {
		if check == nil {
			continue
		}
		if err := check(text); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	return storage.WriteFileAtomic(outPath, rawJSON, 0o644)
}

// verifyCookieValuesAbsent ensures non-empty values and composite sub-tokens for
// cookies never appear in serialized receipt text.
func verifyCookieValuesAbsent(rawJSON, cookie string, keys ...string) error {
	return sitecheck.VerifyCookieValuesAbsent(rawJSON, cookie, keys...)
}

// parseHLSPlaylistSummary extracts only structural metadata from an HLS playlist
// (tag names/counts, relative entry count, entry extensions). No URI or token text.
func parseHLSPlaylistSummary(status int, contentType string, raw []byte, includeFirstLine bool) map[string]any {
	tags := map[string]int{}
	entries, relative := 0, 0
	exts := map[string]int{}
	mapBeforeFirstEntry := false
	firstLine := ""
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if includeFirstLine && i == 0 {
			firstLine = line
			if len(firstLine) > 7 {
				firstLine = firstLine[:7]
			}
		}
		if strings.HasPrefix(line, "#") {
			name, _, _ := strings.Cut(line, ":")
			tags[name]++
			if name == "#EXT-X-MAP" && entries == 0 {
				mapBeforeFirstEntry = true
			}
			continue
		}
		entries++
		if !strings.HasPrefix(strings.ToLower(line), "http") {
			relative++
		}
		pathPart, _, _ := strings.Cut(line, "?")
		exts[strings.ToLower(filepath.Ext(pathPart))]++
	}
	summary := map[string]any{
		"status":              status,
		"contentType":         contentType,
		"bytes":               len(raw),
		"tags":                tags,
		"entries":             entries,
		"relativeEntries":     relative,
		"entryExt":            exts,
		"mapBeforeFirstEntry": mapBeforeFirstEntry,
	}
	if includeFirstLine {
		summary["startsWith"] = firstLine
	}
	return summary
}

// resolveReceiptCommit returns the current source commit (with -dirty when the
// working tree has modifications) via tools/internal/build.HeadInfo, falling back
// to dist/trace-dev/VERSION.txt when git metadata is unavailable.
func resolveReceiptCommit(root string) string {
	if short, dirty, err := build.HeadInfo(root); err == nil && short != "" {
		if dirty {
			return short + "-dirty"
		}
		return short
	}
	raw, err := os.ReadFile(filepath.Join(root, "dist", "trace-dev", "VERSION.txt"))
	if err != nil {
		return ""
	}
	return build.ParseVersionFile(string(raw))["commit"]
}

func readEnvCookieFile(root, envKey string) (string, error) {
	f, err := os.Open(filepath.Join(root, ".env.local"))
	if err != nil {
		return "", errors.New(".env.local unreadable")
	}
	defer f.Close()

	var path string
	prefix := envKey + "="
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), prefix); ok {
			path = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	if path == "" {
		return "", fmt.Errorf("%s is not set", envKey)
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s unreadable", envKey)
	}
	return strings.TrimSpace(string(raw)), nil
}

func cookieValue(cookie, key string) string {
	for _, part := range strings.Split(cookie, ";") {
		if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok && k == key && len(v) >= 4 {
			return v
		}
	}
	return ""
}

// redactURLs replaces scheme://... URL tokens with "[URL]" without truncating
// non-URL text such as "http=200" or trailing error context.
func redactURLs(s string) string {
	return reRedactURL.ReplaceAllString(s, "[URL]")
}

func redact(s, cookie string) string {
	pairs := sitecheck.ParseCookiePairs(cookie)
	var secrets []string
	for k, v := range pairs {
		secrets = append(secrets, sitecheck.CookieSecretVariants(k, v)...)
	}
	// Replace longer secrets first so composite values (e.g. "1.0.0-<tok>")
	// are scrubbed cleanly rather than leaving prefixes behind.
	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})
	for _, sec := range secrets {
		s = strings.ReplaceAll(s, sec, "[REDACTED]")
	}
	return redactURLs(s)
}

func firstCachedPartFile(item library.ItemMetadata) (string, error) {
	if len(item.Parts) == 0 {
		return "", errors.New("cached item has no parts")
	}
	if strings.TrimSpace(item.Parts[0].File) == "" {
		return "", errors.New("cached item first part has empty file path")
	}
	return item.Parts[0].File, nil
}

func fatal(msg string) {
	fmt.Fprintln(os.Stderr, "actcheck:", msg)
	os.Exit(2)
}
