package sitecheck

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
)

var safeCookieStructuralTokens = map[string]bool{
	"true": true, "false": true, "null": true, "none": true, "undefined": true,
	"pass": true, "work": true, "video": true, "note": true, "user": true,
	"active": true, "douyin": true, "skipped": true, "unavailable": true,
	"empty_body": true, "non_json": true, "aweme_list": true, "has_more": true,
	"status_code": true, "cursor": true, "max_cursor": true, "min_cursor": true,
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isCookieSecretCandidate(key, val string) bool {
	v := strings.Trim(strings.TrimSpace(val), `"'`)
	if len(v) < 4 {
		return false
	}
	if safeCookieStructuralTokens[strings.ToLower(v)] {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "is_staff_user", "login_time":
		return false
	}
	if isAllASCIIDigits(v) && len(v) < 8 {
		return false
	}
	return true
}

// CookieSecretVariants extracts raw, URL-encoded/decoded, and composite sub-token
// secret variants from one Cookie key/value pair while exempting boolean/null literals,
// short numeric metadata, and safe structural receipt schema tokens.
func CookieSecretVariants(key, val string) []string {
	v := strings.Trim(strings.TrimSpace(val), `"'`)
	if !isCookieSecretCandidate(key, v) {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if !isCookieSecretCandidate(key, s) || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	addWithEscaped := func(s string) {
		add(s)
		if esc := url.QueryEscape(s); esc != s {
			add(esc)
		}
	}
	addWithEscaped(v)
	unwrapped := v
	if unesc, err := url.QueryUnescape(v); err == nil && unesc != v {
		add(unesc)
		unwrapped = unesc
	}
	// Register sub-tokens of composite site cookies (e.g. "1.0.0-<token>", "<token>|<ts>|...").
	if after, ok := strings.CutPrefix(unwrapped, "1.0.0-"); ok && len(after) >= 6 {
		addWithEscaped(after)
	}
	for _, seg := range strings.Split(unwrapped, "|") {
		if len(seg) >= 8 && !isAllASCIIDigits(seg) {
			addWithEscaped(seg)
		}
	}
	return out
}

// ParseCookiePairs parses a raw Cookie header into key/value pairs, trimming
// surrounding whitespace and quotes.
func ParseCookiePairs(rawCookie string) map[string]string {
	out := make(map[string]string)
	for _, part := range strings.Split(rawCookie, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}

// VerifyCookieValuesAbsent ensures no secret value or composite sub-token from
// rawCookie appears in rawJSON. Named requiredKeys are checked first, followed by
// all parsed cookie pairs via CookieSecretVariants. Returned errors never echo raw secrets.
func VerifyCookieValuesAbsent(rawJSON, rawCookie string, requiredKeys ...string) error {
	pairs := ParseCookiePairs(rawCookie)
	for _, key := range requiredKeys {
		val := pairs[key]
		if len(val) < 4 {
			continue
		}
		if !safeCookieStructuralTokens[strings.ToLower(val)] && strings.Contains(rawJSON, val) {
			return fmt.Errorf("sitecheck: receipt would contain secret cookie %s; not written", key)
		}
		for _, cand := range CookieSecretVariants(key, val) {
			if strings.Contains(rawJSON, cand) {
				return fmt.Errorf("sitecheck: receipt would contain secret cookie %s; not written", key)
			}
		}
	}
	keys := make([]string, 0, len(pairs))
	for k := range pairs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, cand := range CookieSecretVariants(k, pairs[k]) {
			if strings.Contains(rawJSON, cand) {
				return fmt.Errorf("sitecheck: receipt would contain secret cookie %s; not written", k)
			}
		}
	}
	return nil
}
