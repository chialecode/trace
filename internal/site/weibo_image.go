package site

import (
	"net/url"
	"strings"
)

var weiboKnownLargeUpgradeTiers = []string{
	"/oslarge/",
	"/large/",
	"/mw2000/",
	"/orj1080/",
	"/orj960/",
	"/bmiddle/",
	"/mw690/",
	"/mw1024/",
	"/orj360/",
	"/orj480/",
}

// IsRewritableWeiboSinaimgPhotoHost reports whether host is an explicit Weibo
// photo CDN host (wx[1-4], ww[1-4], ws[1-4], wt[1-4] under .sinaimg.cn) whose
// paths follow the standard Weibo size-tier layout and therefore safely support
// /large/ promotion, /oslarge/ watermark-free companion rewriting, and
// same-family 1..4 edge-host swaps.
//
// Non-Weibo-photo sinaimg.cn subdomains — such as Sina Blog (s1..s16.sinaimg.cn),
// Sina portal/news hosts (n/k/p/r*.sinaimg.cn), access-controlled zzx.sinaimg.cn,
// video/LivePhoto *.us.sinaimg.cn, and avatar tva*/tvax*/eva* hosts — return false
// and must never be path- or host-rewritten.
func IsRewritableWeiboSinaimgPhotoHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	const suffix = ".sinaimg.cn"
	if !strings.HasSuffix(h, suffix) {
		return false
	}
	sub := strings.TrimSuffix(h, suffix)
	if len(sub) != 3 || sub[0] != 'w' {
		return false
	}
	switch sub[1] {
	case 'x', 'w', 's', 't':
	default:
		return false
	}
	return sub[2] >= '1' && sub[2] <= '4'
}

// HasWeiboSignedQueryMarker reports whether raw contains Weibo ephemeral media
// signature parameters (ssig / Expires / KID) in plain or percent-encoded form.
func HasWeiboSignedQueryMarker(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return false
	}
	for _, marker := range []string{
		"ssig=", "expires=", "kid=",
		"ssig%3d", "expires%3d", "kid%3d",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// HasWeiboQueryOrSignedMarker reports whether rawURL (or its parsed URL u)
// carries any query string, trailing question mark, or Weibo signed marker.
// Query-signed/parameterized sinaimg URLs must never have their path segments
// or CDN hosts rewritten because Sina's HMAC signature binds the original URL
// and mutation causes HTTP 403.
func HasWeiboQueryOrSignedMarker(rawURL string, u *url.URL) bool {
	if HasWeiboSignedQueryMarker(rawURL) {
		return true
	}
	if u != nil && (strings.TrimSpace(u.RawQuery) != "" || u.ForceQuery) {
		return true
	}
	return false
}

// IsWeiboGIFImageURL reports whether rawURL points to a .gif image path.
func IsWeiboGIFImageURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		s := strings.ToLower(strings.TrimSpace(rawURL))
		if q := strings.IndexByte(s, '?'); q >= 0 {
			s = s[:q]
		}
		if f := strings.IndexByte(s, '#'); f >= 0 {
			s = s[:f]
		}
		return strings.HasSuffix(s, ".gif")
	}
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(u.Path)), ".gif")
}

// IsWeiboOSLargeSinaimgURL reports whether rawURL points at a sinaimg.cn
// /oslarge/ path (regardless of host rewritability or query signature, so
// callers can still apply /oslarge/ magic-byte validation).
func IsWeiboOSLargeSinaimgURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if !MatchDomainSuffix(host, []string{"sinaimg.cn"}) {
		return false
	}
	segs := SplitCleanPath(u.Path)
	return len(segs) >= 2 && strings.EqualFold(segs[0], "oslarge")
}

func parseRewritableWeiboPhotoURL(rawURL string, requireHTTPS bool) (*url.URL, string, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return nil, "", false
	}
	if requireHTTPS && !strings.EqualFold(u.Scheme, "https") {
		return nil, "", false
	}
	if HasWeiboQueryOrSignedMarker(rawURL, u) {
		return nil, "", false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if !IsRewritableWeiboSinaimgPhotoHost(host) {
		return nil, "", false
	}
	if port := u.Port(); port != "" && port != "443" {
		return nil, "", false
	}
	return u, host, true
}

// RewriteWeiboSinaimgPath rewrites a public, unsigned Weibo photo CDN size
// segment (e.g. /mw2000/, /large/, /orj960/) to targetSize (such as "oslarge")
// ONLY on explicitly allowlisted Weibo photo hosts (wx/ww/ws/wt[1-4].sinaimg.cn).
// Query-signed/parameterized URLs and all non-photo sinaimg.cn hosts are never
// rewritten because path mutation breaks HMAC signatures or returns HTTP 403.
func RewriteWeiboSinaimgPath(rawURL, targetSize string) (string, bool) {
	targetSize = strings.Trim(strings.TrimSpace(targetSize), "/")
	if targetSize == "" {
		return "", false
	}
	u, _, ok := parseRewritableWeiboPhotoURL(rawURL, false)
	if !ok {
		return "", false
	}
	segs := SplitCleanPath(u.Path)
	if len(segs) < 2 {
		return "", false
	}
	switch strings.ToLower(segs[0]) {
	case "mw690", "mw1024", "mw2000", "large", "bmiddle", "orj360", "orj480", "orj960", "orj1080", "woriginal":
		segs[0] = targetSize
		cloned := *u
		cloned.Path = "/" + strings.Join(segs, "/")
		return cloned.String(), true
	default:
		return "", false
	}
}

// RewriteWeiboWatermarkFreeImageURL rewrites a public, unsigned static Weibo
// photo CDN URL (explicitly allowlisted wx/ww/ws/wt[1-4].sinaimg.cn) to the
// /oslarge/ watermark-free companion path segment. Animated .gif URLs,
// query-signed/parameterized URLs, and all non-photo sinaimg.cn hosts are left
// untouched.
func RewriteWeiboWatermarkFreeImageURL(rawURL string) (string, bool) {
	if IsWeiboGIFImageURL(rawURL) {
		return "", false
	}
	return RewriteWeiboSinaimgPath(rawURL, "oslarge")
}

// FallbackWeiboOSLargeToLargeURL rewrites a public, unsigned Weibo photo CDN
// /oslarge/ URL back to /large/. Signed URLs and non-allowlisted hosts return
// ("", false).
func FallbackWeiboOSLargeToLargeURL(rawURL string) (string, bool) {
	u, _, ok := parseRewritableWeiboPhotoURL(rawURL, false)
	if !ok {
		return "", false
	}
	segs := SplitCleanPath(u.Path)
	if len(segs) < 2 || !strings.EqualFold(segs[0], "oslarge") {
		return "", false
	}
	segs[0] = "large"
	cloned := *u
	cloned.Path = "/" + strings.Join(segs, "/")
	return cloned.String(), true
}

// IsWeiboCompressedSinaimgSegment reports whether the first path segment of a
// sinaimg.cn image URL represents a known compressed or cropped preview tier
// (e.g. thumbnail, bmiddle, orj960, orj1080, mw690, crop.*).
func IsWeiboCompressedSinaimgSegment(seg string) bool {
	seg = strings.ToLower(strings.TrimSpace(seg))
	if strings.HasPrefix(seg, "crop.") {
		return true
	}
	switch seg {
	case "thumbnail", "thumb150", "thumb180", "thumb300",
		"wap180", "wap360", "wap720",
		"bmiddle", "orj360", "orj480", "orj960", "orj1080",
		"mw600", "mw690", "mw1024",
		"small", "square":
		return true
	default:
		return false
	}
}

// WeiboImageURLLooksCompressed reports whether rawURL is a sinaimg.cn (or
// synthetic loopback) image URL whose leading path segment is a compressed or
// cropped preview tier.
func WeiboImageURLLooksCompressed(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if !MatchDomainSuffix(host, []string{"sinaimg.cn"}) && !IsLoopbackHost(host) {
		return false
	}
	segs := SplitCleanPath(u.Path)
	if len(segs) < 2 {
		return false
	}
	return IsWeiboCompressedSinaimgSegment(segs[0])
}

func weiboAlternateEdgeURLsParsed(u *url.URL, host string) []string {
	prefix := host[:2]
	out := make([]string, 0, 3)
	for d := byte('1'); d <= '4'; d++ {
		h := prefix + string(d) + ".sinaimg.cn"
		if h == host {
			continue
		}
		cp := *u
		cp.Host = h
		out = append(out, cp.String())
	}
	return out
}

func weiboLargeTierUpgradeURL(u *url.URL) (string, bool) {
	for _, tier := range weiboKnownLargeUpgradeTiers {
		if strings.HasPrefix(u.Path, tier) {
			if tier != "/large/" {
				cp := *u
				cp.Path = "/large/" + strings.TrimPrefix(u.Path, tier)
				return cp.String(), true
			}
			return "", false
		}
	}
	return "", false
}

// WeiboAlternateEdgeImageURLs returns the 3 same-family edge mirror URLs
// (wx/ww/ws/wt[1-4].sinaimg.cn) for a public, unsigned HTTPS Weibo photo URL.
// Signed/parameterized URLs and non-allowlisted hosts return nil.
func WeiboAlternateEdgeImageURLs(rawURL string) []string {
	u, host, ok := parseRewritableWeiboPhotoURL(rawURL, true)
	if !ok {
		return nil
	}
	return weiboAlternateEdgeURLsParsed(u, host)
}

// AppendWeiboFallbackImageCandidates appends canonical origin URLs (and at most
// same-host /large/ tier upgrades for non-/large/ unsigned Weibo photo CDN URLs)
// without expanding mirror hosts, so public CDN fallback queries each distinct
// image path once instead of multiplying by 4 mirrors.
func AppendWeiboFallbackImageCandidates(dst []string, urls []string) []string {
	for _, raw := range urls {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			dst = append(dst, trimmed)
		}
	}
	for _, raw := range urls {
		u, _, ok := parseRewritableWeiboPhotoURL(raw, true)
		if !ok {
			continue
		}
		if upgraded, ok := weiboLargeTierUpgradeURL(u); ok {
			dst = append(dst, upgraded)
		}
	}
	return dst
}

// ExpandWeiboImageCandidates preserves the caller's ordered URLs first and
// appends deduplicated same-family edge hosts (wx/ww/ws/wt[1-4].sinaimg.cn)
// and /large/ size-tier upgrades ONLY for unsigned HTTPS URLs on explicit
// Weibo photo CDN hosts. Non-photo sinaimg.cn hosts and signed/parameterized
// URLs are never path- or host-rewritten.
func ExpandWeiboImageCandidates(urls []string) []string {
	var out []string
	seen := make(map[string]bool, len(urls)*4)
	add := func(u string) {
		u = strings.TrimSpace(u)
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	for _, raw := range urls {
		add(raw)
	}
	for _, raw := range urls {
		u, host, ok := parseRewritableWeiboPhotoURL(raw, true)
		if !ok {
			continue
		}
		for _, alt := range weiboAlternateEdgeURLsParsed(u, host) {
			add(alt)
		}
		if upgraded, ok := weiboLargeTierUpgradeURL(u); ok {
			add(upgraded)
		}
	}
	return out
}

// WeiboCanonicalImageDedupKey collapses mirror-equivalent unsigned Weibo photo
// CDN URLs (wx/ww/ws/wt[1-4].sinaimg.cn) to a canonical key while keeping
// signed URLs and non-allowlisted hosts distinct.
func WeiboCanonicalImageDedupKey(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return trimmed
	}
	return WeiboPublicImageCDNFallbackDedupKey(u, trimmed)
}

// WeiboPublicImageCDNFallbackDedupKey computes the mirror-collapsed dedup key
// for an already-parsed URL when eligible (unsigned allowlisted Weibo photo
// host on default port), falling back to cleanOrigin otherwise.
func WeiboPublicImageCDNFallbackDedupKey(parsed *url.URL, cleanOrigin string) string {
	if parsed != nil && parsed.RawQuery == "" && (parsed.Port() == "" || parsed.Port() == "443") {
		host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
		if IsRewritableWeiboSinaimgPhotoHost(host) {
			scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
			if scheme == "" {
				scheme = "https"
			}
			return scheme + "://w*.sinaimg.cn" + parsed.EscapedPath()
		}
	}
	return cleanOrigin
}
