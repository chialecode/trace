package site

import (
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultHostCooldownMaxEntries is the default cap on tracked per-site host
	// cooldown entries when HostCooldownOptions.MaxEntries is not positive.
	DefaultHostCooldownMaxEntries = 256
)

// HostCooldownOptions configures a concurrency-safe, bounded per-site host cooldown table.
type HostCooldownOptions struct {
	// MaxEntries bounds total tracked entries across all sites (defaults to DefaultHostCooldownMaxEntries).
	MaxEntries int
	// HostKey extracts a normalized host key from a candidate URL (defaults to CanonicalHostKey).
	HostKey func(rawURL string) string
	// Now provides the clock used for expiry and eviction ordering (defaults to time.Now).
	Now func() time.Time
}

// HostCooldownEntry snapshots an active cooldown window for a host.
type HostCooldownEntry struct {
	RecordedAt time.Time
	ExpiresAt  time.Time
}

type hostCooldownKey struct {
	site ID
	host string
}

// HostCooldown tracks bounded per-site temporary cooldowns for failing media/CDN hosts
// and stably deprioritizes cooled candidates behind healthy mirrors without dropping URLs.
// The zero value is safe to use with default options.
type HostCooldown struct {
	mu         sync.Mutex
	maxEntries int
	hostKeyFn  func(rawURL string) string
	nowFn      func() time.Time
	entries    map[hostCooldownKey]HostCooldownEntry
}

// NewHostCooldown constructs a HostCooldown with normalized bounds and defaults.
func NewHostCooldown(opts HostCooldownOptions) *HostCooldown {
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultHostCooldownMaxEntries
	}
	hostKeyFn := opts.HostKey
	if hostKeyFn == nil {
		hostKeyFn = CanonicalHostKey
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &HostCooldown{
		maxEntries: maxEntries,
		hostKeyFn:  hostKeyFn,
		nowFn:      nowFn,
		entries:    make(map[hostCooldownKey]HostCooldownEntry),
	}
}

// CanonicalHostKey extracts a canonical host key from rawURL: lowercased hostname
// with default HTTP/HTTPS ports (:80/:443) stripped and non-default ports preserved.
func CanonicalHostKey(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return CanonicalHostKeyFromURL(u)
}

// CanonicalHostKeyFromURL extracts a canonical host key from a parsed URL: lowercased
// hostname with default HTTP/HTTPS ports (:80/:443) stripped and non-default ports preserved.
func CanonicalHostKeyFromURL(u *url.URL) string {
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

func normalizeCooldownSite(siteID ID) ID {
	return ID(strings.ToLower(strings.TrimSpace(string(siteID))))
}

func normalizeCooldownHost(host string) string {
	return strings.ToLower(strings.TrimSpace(host))
}

func (c *HostCooldown) effectiveMaxEntries() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	return DefaultHostCooldownMaxEntries
}

func (c *HostCooldown) hostKey(rawURL string) string {
	if c.hostKeyFn != nil {
		return normalizeCooldownHost(c.hostKeyFn(rawURL))
	}
	return CanonicalHostKey(rawURL)
}

func (c *HostCooldown) nowUTC() time.Time {
	if c.nowFn != nil {
		return c.nowFn().UTC()
	}
	return time.Now().UTC()
}

// NoteFailure records a bounded per-site cooldown for rawURL's normalized host.
// An active longer cooldown on the same (site, host) is never shortened by a shorter TTL.
func (c *HostCooldown) NoteFailure(siteID ID, rawURL string, ttl time.Duration) {
	if c == nil || ttl <= 0 {
		return
	}
	host := c.hostKey(rawURL)
	if host == "" {
		return
	}
	c.NoteFailureHost(siteID, host, ttl)
}

// NoteFailureHost records a bounded per-site cooldown for a normalized host key using the current clock.
func (c *HostCooldown) NoteFailureHost(siteID ID, host string, ttl time.Duration) {
	if c == nil || ttl <= 0 {
		return
	}
	c.NoteFailureHostAt(siteID, host, c.nowUTC(), ttl)
}

// NoteFailureHostAt records a bounded per-site cooldown anchored at recordedAt with duration ttl.
// Entries already expired relative to the current clock are ignored, and existing longer
// expirations on the same (site, host) are preserved.
func (c *HostCooldown) NoteFailureHostAt(siteID ID, host string, recordedAt time.Time, ttl time.Duration) {
	if c == nil || ttl <= 0 || recordedAt.IsZero() {
		return
	}
	normHost := normalizeCooldownHost(host)
	if normHost == "" {
		return
	}
	sid := normalizeCooldownSite(siteID)
	now := c.nowUTC()
	recAt := recordedAt.UTC()
	exp := recAt.Add(ttl)
	if !exp.After(now) {
		return
	}

	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[hostCooldownKey]HostCooldownEntry)
	}
	key := hostCooldownKey{site: sid, host: normHost}
	if prev, ok := c.entries[key]; ok {
		if prev.ExpiresAt.After(exp) {
			exp = prev.ExpiresAt
		}
		if prev.RecordedAt.After(recAt) {
			recAt = prev.RecordedAt
		}
	}
	c.entries[key] = HostCooldownEntry{
		RecordedAt: recAt,
		ExpiresAt:  exp,
	}
	c.enforceMaxEntriesLocked(now)
	c.mu.Unlock()
}

func (c *HostCooldown) enforceMaxEntriesLocked(now time.Time) {
	maxEntries := c.effectiveMaxEntries()
	if len(c.entries) <= maxEntries {
		return
	}
	for k, v := range c.entries {
		if !v.ExpiresAt.After(now) {
			delete(c.entries, k)
		}
	}
	for len(c.entries) > maxEntries {
		var (
			evictKey hostCooldownKey
			evictVal HostCooldownEntry
			hasEvict bool
		)
		for k, v := range c.entries {
			if !hasEvict ||
				v.ExpiresAt.Before(evictVal.ExpiresAt) ||
				(v.ExpiresAt.Equal(evictVal.ExpiresAt) && v.RecordedAt.Before(evictVal.RecordedAt)) ||
				(v.ExpiresAt.Equal(evictVal.ExpiresAt) && v.RecordedAt.Equal(evictVal.RecordedAt) &&
					(k.site < evictKey.site || (k.site == evictKey.site && k.host < evictKey.host))) {
				evictKey = k
				evictVal = v
				hasEvict = true
			}
		}
		if !hasEvict {
			break
		}
		delete(c.entries, evictKey)
	}
}

// NoteHealthy clears any active cooldown for rawURL's normalized host on siteID.
func (c *HostCooldown) NoteHealthy(siteID ID, rawURL string) {
	if c == nil {
		return
	}
	host := c.hostKey(rawURL)
	if host == "" {
		return
	}
	c.NoteHealthyHost(siteID, host)
}

// NoteHealthyHost clears any active cooldown for host on siteID.
func (c *HostCooldown) NoteHealthyHost(siteID ID, host string) {
	if c == nil {
		return
	}
	normHost := normalizeCooldownHost(host)
	if normHost == "" {
		return
	}
	sid := normalizeCooldownSite(siteID)
	c.mu.Lock()
	if len(c.entries) > 0 {
		delete(c.entries, hostCooldownKey{site: sid, host: normHost})
	}
	c.mu.Unlock()
}

// IsCooled reports whether rawURL's normalized host is currently in cooldown for siteID.
func (c *HostCooldown) IsCooled(siteID ID, rawURL string) bool {
	if c == nil {
		return false
	}
	host := c.hostKey(rawURL)
	if host == "" {
		return false
	}
	return c.IsHostCooled(siteID, host)
}

// IsHostCooled reports whether host is currently in active cooldown for siteID.
func (c *HostCooldown) IsHostCooled(siteID ID, host string) bool {
	if c == nil {
		return false
	}
	normHost := normalizeCooldownHost(host)
	if normHost == "" {
		return false
	}
	sid := normalizeCooldownSite(siteID)
	now := c.nowUTC()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) == 0 {
		return false
	}
	key := hostCooldownKey{site: sid, host: normHost}
	entry, ok := c.entries[key]
	if !ok {
		return false
	}
	if !entry.ExpiresAt.After(now) {
		delete(c.entries, key)
		return false
	}
	return true
}

// Len returns the current number of stored cooldown entries across all sites.
func (c *HostCooldown) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// OrderURLs stably moves candidate URLs whose normalized host is currently in cooldown
// for siteID behind healthy candidates, preserving caller priority among healthy URLs
// and ordering cooled URLs by earliest expiry (tie-breaking by earliest failure time).
// Candidate URLs are never dropped and the input slice is never mutated.
func (c *HostCooldown) OrderURLs(siteID ID, urls []string) []string {
	if c == nil || len(urls) <= 1 {
		return urls
	}
	sid := normalizeCooldownSite(siteID)
	now := c.nowUTC()

	c.mu.Lock()
	if len(c.entries) == 0 {
		c.mu.Unlock()
		return urls
	}
	var cooled map[string]HostCooldownEntry
	for k, v := range c.entries {
		if !v.ExpiresAt.After(now) {
			delete(c.entries, k)
			continue
		}
		if k.site != sid {
			continue
		}
		if cooled == nil {
			cooled = make(map[string]HostCooldownEntry)
		}
		cooled[k.host] = v
	}
	c.mu.Unlock()
	if len(cooled) == 0 {
		return urls
	}

	type candidate struct {
		url    string
		cooled bool
		entry  HostCooldownEntry
	}
	items := make([]candidate, len(urls))
	anyCooled := false
	for i, raw := range urls {
		entry, bad := cooled[c.hostKey(raw)]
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
			if !items[i].entry.ExpiresAt.Equal(items[j].entry.ExpiresAt) {
				return items[i].entry.ExpiresAt.Before(items[j].entry.ExpiresAt)
			}
			if !items[i].entry.RecordedAt.Equal(items[j].entry.RecordedAt) {
				return items[i].entry.RecordedAt.Before(items[j].entry.RecordedAt)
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

// PruneBoundedHostTimestamps removes entries older than ttl relative to now and
// evicts the oldest remaining keys until len(entries) <= maxEntries.
func PruneBoundedHostTimestamps(entries map[string]time.Time, now time.Time, ttl time.Duration, maxEntries int) {
	if len(entries) == 0 {
		return
	}
	if maxEntries <= 0 {
		maxEntries = DefaultHostCooldownMaxEntries
	}
	if len(entries) <= maxEntries {
		return
	}
	if ttl > 0 {
		for k, at := range entries {
			if !at.Add(ttl).After(now) {
				delete(entries, k)
			}
		}
	}
	for len(entries) > maxEntries {
		var (
			evictKey string
			evictAt  time.Time
			hasEvict bool
		)
		for k, at := range entries {
			if !hasEvict || at.Before(evictAt) || (at.Equal(evictAt) && k < evictKey) {
				evictKey = k
				evictAt = at
				hasEvict = true
			}
		}
		if !hasEvict {
			break
		}
		delete(entries, evictKey)
	}
}
