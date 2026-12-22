// Package mediaview provides the reusable full-screen image viewer, video
// player, in-memory decoded image loader, and shared presentation helpers for
// TRACE mobile pages (FR-MOB-011..014, NFR-MOB-DATA-001).
package mediaview

import (
	"fmt"
	"hash/fnv"
	"html"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"github.com/egoist/mygo/ui"
)

// SiteLabel maps a canonical site ID to its short Chinese display label (docs/ui.md §3.4).
func SiteLabel(site string) string {
	switch strings.ToLower(strings.TrimSpace(site)) {
	case "bilibili":
		return "B 站"
	case "douyin":
		return "抖音"
	case "weibo":
		return "微博"
	case "x":
		return "X"
	default:
		return strings.TrimSpace(site)
	}
}

// FormatPubTime formats a Unix timestamp (seconds) into desktop-matching Chinese text.
func FormatPubTime(pubTs int64, now time.Time) string {
	if pubTs <= 0 {
		return ""
	}
	t := time.Unix(pubTs, 0).In(now.Location())
	d := now.Sub(t)
	if d >= 0 && d < time.Minute {
		return "刚刚"
	}
	if d >= 0 && d < time.Hour {
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	}
	if d >= 0 && d < 24*time.Hour {
		return fmt.Sprintf("%d 小时前", int(d.Hours()))
	}
	if t.Year() == now.Year() {
		return fmt.Sprintf("%d月%d日 %02d:%02d", int(t.Month()), t.Day(), t.Hour(), t.Minute())
	}
	return fmt.Sprintf("%d年%d月%d日", t.Year(), int(t.Month()), t.Day())
}

// FormatDuration formats seconds as MM:SS or H:MM:SS. Unknown/non-positive
// durations return "" so callers never display fake "0:00".
func FormatDuration(sec int) string {
	if sec <= 0 {
		return ""
	}
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

// FormatBytes formats a byte count into a compact human-readable string.
func FormatBytes(b int64) string {
	if b <= 0 {
		return ""
	}
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case b >= gib:
		return fmt.Sprintf("%.2f GB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.0f KB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

// 8 deterministic avatar placeholder colors per docs/ui.md §5 (no pink).
var avatarPalette = []ui.Color{
	ui.Hex("#2563eb"), // blue
	ui.Hex("#0d9488"), // teal
	ui.Hex("#4f46e5"), // indigo
	ui.Hex("#d97706"), // amber
	ui.Hex("#16a34a"), // green
	ui.Hex("#0891b2"), // cyan
	ui.Hex("#7c3aed"), // purple
	ui.Hex("#475569"), // slate
}

// AvatarPlaceholderColor deterministically selects a non-pink placeholder color from seed.
func AvatarPlaceholderColor(seed string) ui.Color {
	h := fnv.New32a()
	_, _ = h.Write([]byte(seed))
	return avatarPalette[int(h.Sum32())%len(avatarPalette)]
}

// AvatarInitial returns the first visible rune of name for avatar placeholders.
func AvatarInitial(name string) string {
	s := strings.TrimSpace(name)
	if s == "" {
		return "?"
	}
	r, _ := utf8.DecodeRuneInString(s)
	return strings.ToUpper(string(r))
}

// ExtractLinks collects safe http(s):// links from explicit DTO links and inline
// text URLs, deduplicating by normalized URL (handling fragment-stripped item.Links
// and balanced parentheses / IRI paths) while rejecting unsafe schemes, credentials,
// and signed media CDN URLs (DEC-073).
func ExtractLinks(text string, explicit []companionapi.TextLink) []companionapi.TextLink {
	return ExtractLinksForSite("", text, explicit)
}

// ExtractLinksForSite extends ExtractLinks with site-specific safe jump links
// across all 4 supported sites (Weibo #话题#/@昵称/$股票$, Bilibili BV1/av/cv/#话题#,
// Douyin #话题, X @handle/#hashtag/$CASHTAG), unambiguous bare domains, and
// allowlisted legacy sinaweibo:// / "标题 (https://...)" normalization.
func ExtractLinksForSite(siteID, text string, explicit []companionapi.TextLink) []companionapi.TextLink {
	normSite := strings.ToLower(strings.TrimSpace(siteID))
	seen := make(map[string]bool)
	seenBase := make(map[string]bool)
	out := make([]companionapi.TextLink, 0, len(explicit))
	validExplicit := make([]companionapi.TextLink, 0, len(explicit))
	add := func(label, rawURL string, isInline bool) bool {
		resolved := rawURL
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(resolved)), "sinaweibo://") {
			resolved = normalizeMobileLegacyWeiboAppURL(resolved)
		}
		cleanU, ok := normalizeSafeExternalURL(resolved)
		if !ok {
			return false
		}
		normFull := canonicalMobileURLKey(cleanU, false)
		normBase := canonicalMobileURLKey(cleanU, true)
		if seen[normFull] || (isInline && seenBase[normBase]) {
			return false
		}
		seen[normFull] = true
		seenBase[normBase] = true
		lbl := strings.TrimSpace(label)
		if lbl == "" || lbl == cleanU || strings.HasPrefix(strings.ToLower(lbl), "http://") || strings.HasPrefix(strings.ToLower(lbl), "https://") {
			lbl = compactURLDisplay(cleanU)
		}
		out = append(out, companionapi.TextLink{Label: lbl, URL: cleanU})
		return true
	}
	for _, l := range explicit {
		if add(l.Label, l.URL, false) {
			validExplicit = append(validExplicit, out[len(out)-1])
		}
	}

	inlineSpans := scanMobileInlineURLSpans(text)
	for _, sp := range inlineSpans {
		add(sp.label, sp.url, true)
	}

	claimedSpans := append([]mobileURLSpan(nil), inlineSpans...)
	claimedSpans = claimMobileExplicitLinkSpans(text, normSite, validExplicit, claimedSpans)

	bareSpans := scanMobileBareDomainSpans(text, claimedSpans)
	for _, sp := range bareSpans {
		claimedSpans = append(claimedSpans, sp)
		add(sp.label, sp.url, true)
	}

	switch normSite {
	case "x":
		for _, m := range scanMobileXMentions(text, claimedSpans) {
			add(m.Label, m.URL, false)
		}
		for _, h := range scanMobileXHashtags(text, claimedSpans) {
			add(h.Label, h.URL, false)
		}
		for _, c := range scanMobileXCashtags(text, claimedSpans) {
			add(c.Label, c.URL, false)
		}
	case "weibo":
		var wbTags []companionapi.TextLink
		wbTags, claimedSpans = scanMobilePairedHashtags(text, claimedSpans, "weibo")
		for _, h := range wbTags {
			add(h.Label, h.URL, false)
		}
		var wbStocks []companionapi.TextLink
		wbStocks, claimedSpans = scanMobileWeiboStocks(text, claimedSpans)
		for _, st := range wbStocks {
			add(st.Label, st.URL, false)
		}
		for _, m := range scanMobileWeiboMentions(text, claimedSpans) {
			add(m.Label, m.URL, false)
		}
	case "bilibili":
		var biliTags []companionapi.TextLink
		biliTags, claimedSpans = scanMobilePairedHashtags(text, claimedSpans, "bilibili")
		for _, h := range biliTags {
			add(h.Label, h.URL, false)
		}
		for _, ref := range scanMobileBilibiliRefs(text, claimedSpans) {
			add(ref.Label, ref.URL, false)
		}
	case "douyin":
		for _, h := range scanMobileDouyinHashtags(text, claimedSpans) {
			add(h.Label, h.URL, false)
		}
	}
	return out
}

// IsSafeExternalURL reports whether rawURL is a clean http:// or https:// web URL
// without userinfo, control/whitespace/backslash chars, forbidden media CDN hosts,
// or signed/credential query markers.
func IsSafeExternalURL(rawURL string) bool {
	_, ok := normalizeSafeExternalURL(rawURL)
	return ok
}

func normalizeSafeExternalURL(rawURL string) (string, bool) {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return "", false
	}
	for _, r := range s {
		if r <= 0x1f || r == 0x7f || unicode.IsSpace(r) || r == '\\' {
			return "", false
		}
	}
	if hasUnsafeMobileSecretMarker(s) {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil || !u.IsAbs() || u.Host == "" || strings.TrimSpace(u.Hostname()) == "" || u.User != nil {
		return "", false
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if isForbiddenMobileMediaHost(host) {
		return "", false
	}
	u.Scheme = strings.ToLower(u.Scheme)
	return u.String(), true
}

func mobileHostMatchesDomain(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func isForbiddenMobileMediaHost(host string) bool {
	return mobileHostMatchesDomain(host, "video.twimg.com") ||
		host == "video-s.twimg.com" ||
		host == "pbs.twimg.com" ||
		host == "ton.x.com" ||
		host == "ton.twitter.com" ||
		mobileHostMatchesDomain(host, "pscp.tv") ||
		mobileHostMatchesDomain(host, "periscope.tv") ||
		mobileHostMatchesDomain(host, "weibocdn.com") ||
		host == "video.weibo.com" ||
		mobileHostMatchesDomain(host, "sinaimg.cn") ||
		mobileHostMatchesDomain(host, "hdslb.com") ||
		mobileHostMatchesDomain(host, "bilivideo.com") ||
		mobileHostMatchesDomain(host, "bilivideo.cn") ||
		mobileHostMatchesDomain(host, "douyinvod.com") ||
		mobileHostMatchesDomain(host, "douyinpic.com") ||
		mobileHostMatchesDomain(host, "byteimg.com") ||
		mobileHostMatchesDomain(host, "ibytedtos.com") ||
		mobileHostMatchesDomain(host, "snssdk.com")
}

func hasUnsafeMobileSecretMarker(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "authorization: bearer") || strings.Contains(lower, "authorization:bearer") {
		return true
	}
	for _, marker := range []string{
		"x-amz-signature=", "x-amz-signature%3d",
		"x-amz-credential=", "x-amz-credential%3d",
		"x-amz-security-token=", "x-amz-security-token%3d",
		"key-pair-id=", "signature=", "sig=", "ssig=", "expires=",
		"x-expires=", "x-signature=", "policy=", "token=", "access_token=",
		"auth_token=", "ct0=", "kdt=", "twid=", "guest_id=",
		"x-csrf-token=", "x-client-transaction-id=",
		"sessdata=", "bili_jct=", "ac_time_value=", "sessionid=",
		"a_bogus=", "x-bogus=", "w_rid=", "upsig=",
		"sub=", "subp=", "wbpsess=", "xsrf-token=", "x-xsrf-token=",
		"scf=", "alf=", "alc=", "ssologinstate=", "suhb=", "pc_token=", "_t_wm=",
	} {
		idx := strings.Index(lower, marker)
		for idx >= 0 {
			if idx == 0 {
				return true
			}
			prev := lower[idx-1]
			if prev == '?' || prev == '&' || prev == ';' || prev == '#' || prev == '/' || prev == '%' || prev == ':' || prev == '=' {
				return true
			}
			next := strings.Index(lower[idx+len(marker):], marker)
			if next < 0 {
				break
			}
			idx += len(marker) + next
		}
	}
	return false
}

func canonicalMobileURLKey(rawURL string, stripFragment bool) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return rawURL
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	hostPart := host
	if port != "" {
		hostPart += ":" + port
	}
	p := strings.TrimRight(u.EscapedPath(), "/")
	key := scheme + "://" + hostPart + p
	if u.RawQuery != "" {
		key += "?" + u.RawQuery
	}
	if !stripFragment && u.Fragment != "" {
		key += "#" + u.Fragment
	}
	return key
}

// asciiLower lowercases only ASCII bytes 'A'..'Z' -> 'a'..'z', leaving every
// non-ASCII UTF-8 byte untouched so len(asciiLower(s)) == len(s) always holds
// and byte offsets computed on the lowered string can safely slice s.
func asciiLower(s string) string {
	hasUpper := false
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			hasUpper = true
			break
		}
	}
	if !hasUpper {
		return s
	}
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

type mobileURLSpan struct {
	start int
	end   int
	url   string
	label string
}

func mobileSpanOverlaps(s, e int, spans []mobileURLSpan) bool {
	for _, sp := range spans {
		if s < sp.end && e > sp.start {
			return true
		}
	}
	return false
}

func mobileEndsAtSpan(pos int, spans []mobileURLSpan) bool {
	for _, sp := range spans {
		if sp.end == pos {
			return true
		}
	}
	return false
}

func isUnsafeMobileWeiboQueryKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "ssig", "expires", "kid",
		"sub", "subp", "wbpsess", "xsrf-token", "x-xsrf-token",
		"gsid", "scf", "alf", "alc", "suhb", "pc_token", "ssologinstate", "_t_wm",
		"auth_token", "token", "access_token", "sessionid", "sessdata",
		"bili_jct", "cookie", "password", "passwd", "secret":
		return true
	default:
		return false
	}
}

func isSafeMobileWeiboContainerID(cid string) bool {
	if len(cid) < 6 || len(cid) > 64 {
		return false
	}
	if !isMobileASCIIAlnum(cid[0]) {
		return false
	}
	for i := 1; i < len(cid); i++ {
		b := cid[i]
		if !isMobileASCIIAlnum(b) && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func isSafeMobileWeiboUID(uid string) bool {
	if len(uid) < 5 || len(uid) > 19 || uid[0] < '1' || uid[0] > '9' {
		return false
	}
	for i := 1; i < len(uid); i++ {
		if uid[i] < '0' || uid[i] > '9' {
			return false
		}
	}
	return true
}

// normalizeMobileLegacyWeiboAppURL converts strictly allowlisted Weibo mobile deep links
// into canonical desktop HTTPS URLs (mirroring internal/site/weibo.RewriteSafeSinaWeiboAppURL):
//   - sinaweibo://pageinfo?containerid=<cid>... -> https://weibo.com/p/<cid>
//   - sinaweibo://userinfo?uid=<5..19 digits>   -> https://weibo.com/u/<uid>
func normalizeMobileLegacyWeiboAppURL(raw string) string {
	s := strings.TrimSpace(html.UnescapeString(strings.TrimSpace(raw)))
	if s == "" || !strings.HasPrefix(strings.ToLower(s), "sinaweibo://") {
		return ""
	}
	for _, r := range s {
		if r <= 0x1f || r == 0x7f || unicode.IsSpace(r) || r == '\\' {
			return ""
		}
	}
	if hasUnsafeMobileSecretMarker(s) {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || !strings.EqualFold(u.Scheme, "sinaweibo") || u.User != nil || u.Port() != "" {
		return ""
	}
	if u.Path != "" && u.Path != "/" {
		return ""
	}
	q := u.Query()
	for key, vals := range q {
		if isUnsafeMobileWeiboQueryKey(key) {
			return ""
		}
		for _, v := range vals {
			if hasUnsafeMobileSecretMarker(v) {
				return ""
			}
		}
	}
	switch strings.ToLower(u.Host) {
	case "pageinfo":
		cids := q["containerid"]
		if len(cids) != 1 {
			return ""
		}
		cid := strings.TrimSpace(cids[0])
		if !isSafeMobileWeiboContainerID(cid) || hasUnsafeMobileSecretMarker(cid) {
			return ""
		}
		return "https://weibo.com/p/" + cid
	case "userinfo":
		uids := q["uid"]
		if len(uids) != 1 {
			return ""
		}
		uid := strings.TrimSpace(uids[0])
		if !isSafeMobileWeiboUID(uid) {
			return ""
		}
		return "https://weibo.com/u/" + uid
	default:
		return ""
	}
}

func scanMobileInlineURLEnd(s string, start int) int {
	openASCII := start >= 1 && s[start-1] == '('
	openFull := !openASCII && start >= len("（") && strings.HasSuffix(s[:start], "（")
	if openASCII || openFull {
		i := start
		parenDepth := 0
		for i < len(s) {
			r, w := utf8.DecodeRuneInString(s[i:])
			if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || r == '"' || r == '\'' || r == '<' || r == '>' || r == '`' || r == '\\' {
				break
			}
			if openASCII {
				if r == '(' {
					parenDepth++
				} else if r == ')' {
					if parenDepth == 0 {
						break
					}
					parenDepth--
				}
			} else if r == '）' {
				break
			}
			i += w
		}
		return i
	}
	return scanMobileURLEnd(s, start)
}

func isMobileLegacyLabelBoundaryRune(r rune) bool {
	switch r {
	case '，', '。', '：', '；', '！', '？', '、', '（', '）', '(', ')', '【', '】', '《', '》', '"', '\'', ',', ';', ':':
		return true
	default:
		return false
	}
}

func isMobileLikelyLegacyParenthesizedLabel(candLabel, cleanURL string) bool {
	if u, err := url.Parse(cleanURL); err == nil {
		host := strings.ToLower(u.Hostname())
		if host == "weibo.com" || strings.HasSuffix(host, ".weibo.com") ||
			host == "weibo.cn" || strings.HasSuffix(host, ".weibo.cn") ||
			host == "t.cn" {
			return true
		}
	}
	for _, r := range candLabel {
		if r > 0x7e {
			return true
		}
	}
	return false
}

func matchMobileLegacyParenthesizedLabel(text string, urlStart, urlEnd int, isSinaWeibo bool, cleanURL string) (start, end int, label string, ok bool) {
	var closeParen string
	openPos := -1
	switch {
	case urlStart >= 1 && text[urlStart-1] == '(' && urlEnd < len(text) && text[urlEnd] == ')':
		openPos = urlStart - 1
		closeParen = ")"
	case urlStart >= len("（") && strings.HasSuffix(text[:urlStart], "（") && strings.HasPrefix(text[urlEnd:], "）"):
		openPos = urlStart - len("（")
		closeParen = "）"
	default:
		return 0, 0, "", false
	}

	labelEnd := openPos
	hasSpaceBeforeParen := false
	if labelEnd > 0 && text[labelEnd-1] == ' ' {
		hasSpaceBeforeParen = true
		labelEnd--
	}
	if !hasSpaceBeforeParen && closeParen == ")" {
		return 0, 0, "", false
	}
	if labelEnd <= 0 {
		return 0, 0, "", false
	}

	labelStart := labelEnd
	runeCount := 0
	for labelStart > 0 {
		r, w := utf8.DecodeLastRuneInString(text[:labelStart])
		if unicode.IsSpace(r) || isMobileLegacyLabelBoundaryRune(r) {
			break
		}
		labelStart -= w
		runeCount++
		if runeCount > 32 {
			return 0, 0, "", false
		}
	}
	candLabel := strings.TrimSpace(text[labelStart:labelEnd])
	if candLabel == "" || strings.Contains(candLabel, "://") {
		return 0, 0, "", false
	}
	if !isSinaWeibo && !isMobileLikelyLegacyParenthesizedLabel(candLabel, cleanURL) {
		return 0, 0, "", false
	}
	return labelStart, urlEnd + len(closeParen), candLabel, true
}

func scanMobileInlineURLSpans(text string) []mobileURLSpan {
	var out []mobileURLSpan
	lower := asciiLower(text)
	pos := 0
	for pos < len(text) {
		rel := -1
		isSinaWeibo := false
		check := func(idx int, sina bool) {
			if idx >= 0 && (rel < 0 || idx < rel) {
				rel = idx
				isSinaWeibo = sina
			}
		}
		check(strings.Index(lower[pos:], "https://"), false)
		check(strings.Index(lower[pos:], "http://"), false)
		check(strings.Index(lower[pos:], "sinaweibo://"), true)
		if rel < 0 {
			break
		}
		start := pos + rel
		end := scanMobileInlineURLEnd(text, start)
		cand, cleanEnd := trimMobileTrailingURLPunct(text, start, end)
		if cand != "" {
			resolved := cand
			if isSinaWeibo {
				resolved = normalizeMobileLegacyWeiboAppURL(cand)
			}
			spanStart := start
			spanEnd := cleanEnd
			label := ""
			if cleanU, ok := normalizeSafeExternalURL(resolved); ok {
				if legStart, legEnd, legLabel, legOK := matchMobileLegacyParenthesizedLabel(text, start, cleanEnd, isSinaWeibo, cleanU); legOK {
					spanStart = legStart
					spanEnd = legEnd
					label = legLabel
				}
				out = append(out, mobileURLSpan{start: spanStart, end: spanEnd, url: cleanU, label: label})
			} else {
				// Still record the raw span so Pass 3/4 never extract fragments inside unsafe/CDN URLs.
				out = append(out, mobileURLSpan{start: start, end: cleanEnd, url: cand})
			}
		}
		if cleanEnd <= start {
			if isSinaWeibo {
				pos = start + len("sinaweibo://")
			} else {
				pos = start + 4
			}
		} else if len(out) > 0 && out[len(out)-1].end > cleanEnd {
			pos = out[len(out)-1].end
		} else {
			pos = cleanEnd
		}
	}
	return out
}

func claimMobileExplicitLinkSpans(text, siteID string, explicit []companionapi.TextLink, claimed []mobileURLSpan) []mobileURLSpan {
	if text == "" || len(explicit) == 0 {
		return claimed
	}
	claimNeedle := func(needle string) {
		if needle == "" || len(needle) > len(text) {
			return
		}
		cur := 0
		for cur <= len(text)-len(needle) {
			rel := strings.Index(text[cur:], needle)
			if rel < 0 {
				break
			}
			idx := cur + rel
			end := idx + len(needle)
			if !mobileSpanOverlaps(idx, end, claimed) {
				claimed = append(claimed, mobileURLSpan{start: idx, end: end})
				return
			}
			cur = idx + 1
		}
	}
	for _, vl := range explicit {
		lbl := strings.TrimSpace(vl.Label)
		if lbl == "" || lbl == "网页链接" || strings.Contains(lbl, "://") {
			continue
		}
		claimNeedle(lbl)
		if siteID == "weibo" && strings.HasSuffix(lbl, "超话") {
			if base := strings.TrimSpace(strings.TrimSuffix(lbl, "超话")); base != "" {
				claimNeedle("#" + base + "[超话]#")
			}
		}
	}
	return claimed
}

var knownMobileBareWebTLDs = map[string]bool{
	"com": true, "org": true, "net": true, "edu": true, "gov": true,
	"io": true, "dev": true, "app": true, "me": true, "co": true,
	"ai": true, "sh": true, "fm": true,
	"cn": true, "jp": true, "uk": true, "de": true, "fr": true,
	"kr": true, "tw": true, "hk": true, "sg": true, "tv": true,
	"cc": true, "gg": true, "xyz": true, "info": true, "biz": true,
	"news": true, "site": true, "tech": true, "blog": true, "wiki": true,
	"ee": true, "be": true, "ly": true, "to": true, "so": true,
}

func scanMobileBareDomainCandidateEnd(s string, start int) int {
	i := start
	inPathOrQuery := false
	inNonASCIISeg := false
	var prevRune rune
	for i < len(s) {
		r, w := utf8.DecodeRuneInString(s[i:])
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || r == '"' || r == '\'' || r == '<' || r == '>' || r == '`' || r == '\\' || r == '@' {
			break
		}
		if r == '/' || r == '?' || r == '#' {
			inPathOrQuery = true
		}
		if r > 0x7e {
			if (r >= 0xFF00 && r <= 0xFFEF) || unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.IsSpace(r) {
				break
			}
			isCJK := unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
			if isCJK {
				isDelim := prevRune == '/' || prevRune == '?' || prevRune == '&' || prevRune == '=' || prevRune == '#' || prevRune == '_' || prevRune == '-' || prevRune == '%' || prevRune == '+' || prevRune == ':'
				if !inPathOrQuery || (!inNonASCIISeg && !isDelim) {
					break
				}
				inNonASCIISeg = true
			} else if inPathOrQuery {
				inNonASCIISeg = true
			} else {
				break
			}
		} else if r == '/' || r == '?' || r == '&' || r == '=' || r == '#' || r == '_' || r == '-' || r == '%' || r == '+' || r == ':' {
			inNonASCIISeg = false
		}
		prevRune = r
		i += w
	}
	return i
}

func isUnambiguousMobileBareWebURL(cand string) bool {
	if cand == "" || strings.Contains(cand, "://") || strings.Contains(cand, "@") || strings.Contains(cand, "…") {
		return false
	}
	hostEnd := strings.IndexAny(cand, "/?#")
	host := cand
	if hostEnd >= 0 {
		host = cand[:hostEnd]
	}
	if host == "" || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || strings.Contains(host, "..") {
		return false
	}
	parts := strings.Split(strings.ToLower(host), ".")
	if len(parts) < 2 {
		return false
	}
	tld := parts[len(parts)-1]
	if !knownMobileBareWebTLDs[tld] {
		return false
	}
	for _, p := range parts {
		if p == "" || strings.HasPrefix(p, "-") || strings.HasSuffix(p, "-") {
			return false
		}
		for i := 0; i < len(p); i++ {
			b := p[i]
			if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-') {
				return false
			}
		}
	}
	sld := parts[len(parts)-2]
	if len(sld) == 1 && !(sld == "x" && tld == "com") && !(sld == "t" && tld == "co") {
		return false
	}
	return parts[0] == "www" || hostEnd >= 0 || len(sld) >= 2
}

func scanMobileBareDomainSpans(text string, claimed []mobileURLSpan) []mobileURLSpan {
	var out []mobileURLSpan
	for i := 0; i < len(text); {
		r, w := utf8.DecodeRuneInString(text[i:])
		if w <= 0 {
			break
		}
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			i += w
			continue
		}
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:i])
			if (prev >= 'A' && prev <= 'Z') || (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') ||
				prev == '@' || prev == '＠' || prev == '.' || prev == '/' || prev == ':' || prev == '_' || prev == '-' || prev == '#' || prev == '＃' {
				i += w
				continue
			}
		}
		rawEnd := scanMobileBareDomainCandidateEnd(text, i)
		if rawEnd <= i {
			i += w
			continue
		}
		if mobileSpanOverlaps(i, rawEnd, claimed) || mobileSpanOverlaps(i, rawEnd, out) {
			i = rawEnd
			continue
		}
		if strings.HasPrefix(text[rawEnd:], "…") || strings.HasPrefix(text[rawEnd:], "...") {
			i = rawEnd
			continue
		}
		cand, cleanEnd := trimMobileTrailingURLPunct(text, i, rawEnd)
		if strings.HasPrefix(text[cleanEnd:], "…") || strings.HasPrefix(text[cleanEnd:], "...") {
			i = rawEnd
			continue
		}
		if !isUnambiguousMobileBareWebURL(cand) {
			i = rawEnd
			continue
		}
		cleanURL, ok := normalizeSafeExternalURL("https://" + cand)
		if !ok {
			i = rawEnd
			continue
		}
		label := compactURLDisplay(cleanURL)
		out = append(out, mobileURLSpan{start: i, end: cleanEnd, url: cleanURL, label: label})
		i = cleanEnd
	}
	return out
}

func isMobileXHandleByte(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

func isMobileASCIIAlnum(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
}

func scanMobileXMentions(text string, urlSpans []mobileURLSpan) []companionapi.TextLink {
	var out []companionapi.TextLink
	overlapsURL := func(s, e int) bool {
		for _, sp := range urlSpans {
			if s < sp.end && e > sp.start {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(text); {
		r, w := utf8.DecodeRuneInString(text[i:])
		if w <= 0 {
			break
		}
		if r != '@' && r != '＠' {
			i += w
			continue
		}
		handleStart := i + w
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:i])
			if unicode.Is(unicode.Latin, prev) || unicode.IsDigit(prev) ||
				prev == '_' || prev == '-' || prev == '.' || prev == '+' || prev == '%' || prev == '@' || prev == '＠' || prev == '\\' {
				i = handleStart
				continue
			}
			if prev == '/' {
				// Reject bare-domain paths like youtube.com/@channel where a domain token precedes '/'.
				j := i - 1
				for j > 0 {
					pr, pw := utf8.DecodeLastRuneInString(text[:j])
					if pw <= 0 || pr <= 0x20 || unicode.IsSpace(pr) {
						break
					}
					j -= pw
				}
				if strings.Contains(text[j:i-1], ".") {
					i = handleStart
					continue
				}
			}
		}
		end := handleStart
		hasAlnum := false
		for end < len(text) && isMobileXHandleByte(text[end]) {
			if isMobileASCIIAlnum(text[end]) {
				hasAlnum = true
			}
			end++
		}
		n := end - handleStart
		if n == 0 || n > 15 || !hasAlnum {
			if end > handleStart {
				i = end
			} else {
				i = handleStart
			}
			continue
		}
		if end < len(text) {
			next, nw := utf8.DecodeRuneInString(text[end:])
			if next == '@' || next == '＠' {
				i = end
				continue
			}
			if next == '.' && end+nw < len(text) && isMobileASCIIAlnum(text[end+nw]) {
				i = end
				continue
			}
			if next == '/' && end+nw < len(text) {
				after := text[end+nw]
				if isMobileASCIIAlnum(after) || after == '_' || after == '-' {
					i = end
					continue
				}
			}
		}
		if overlapsURL(i, end) {
			i = end
			continue
		}
		handle := text[handleStart:end]
		out = append(out, companionapi.TextLink{
			Label: "@" + handle,
			URL:   "https://x.com/" + handle,
		})
		i = end
	}
	return out
}

func isMobileXHashtagBodyRune(r rune) bool {
	if r == '\uFE0E' || r == '\uFE0F' || r == '\u20E3' {
		return false
	}
	return unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsDigit(r) || r == '_'
}

func isMobileXHashtagDisallowedLeftRune(prev rune) bool {
	if prev == '\uFE0E' || prev == '\uFE0F' {
		return false
	}
	switch prev {
	case '_', '#', '＃', '&':
		return true
	}
	return unicode.IsLetter(prev) || unicode.IsMark(prev) || unicode.IsDigit(prev)
}

func isMobileASCIILetter(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func looksLikeMobileURLPrefixBeforeSlash(text string, slashIdx int) bool {
	j := slashIdx
	for j > 0 {
		r, w := utf8.DecodeLastRuneInString(text[:j])
		if w <= 0 || r <= 0x20 || unicode.IsSpace(r) || (r > 0x7e && ((r >= 0xFF00 && r <= 0xFFEF) || unicode.IsPunct(r) || unicode.IsSymbol(r))) {
			break
		}
		j -= w
	}
	tok := text[j:slashIdx]
	if tok == "" {
		return false
	}
	if strings.Contains(tok, "://") {
		return true
	}
	for k := 1; k+2 < len(tok); k++ {
		if tok[k] != '.' {
			continue
		}
		if isMobileASCIIAlnum(tok[k-1]) && isMobileASCIILetter(tok[k+1]) && isMobileASCIILetter(tok[k+2]) {
			return true
		}
	}
	return false
}

func scanMobileXHashtags(text string, urlSpans []mobileURLSpan) []companionapi.TextLink {
	var out []companionapi.TextLink
	overlapsURL := func(s, e int) bool {
		for _, sp := range urlSpans {
			if s < sp.end && e > sp.start {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(text); {
		r, w := utf8.DecodeRuneInString(text[i:])
		if w <= 0 {
			break
		}
		if r != '#' && r != '＃' {
			i += w
			continue
		}
		tagStart := i + w
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:i])
			if isMobileXHashtagDisallowedLeftRune(prev) {
				i = tagStart
				continue
			}
			if prev == '/' && looksLikeMobileURLPrefixBeforeSlash(text, i-1) {
				i = tagStart
				continue
			}
		}
		end := tagStart
		hasLetter := false
		for end < len(text) {
			br, bw := utf8.DecodeRuneInString(text[end:])
			if bw <= 0 || !isMobileXHashtagBodyRune(br) {
				break
			}
			if unicode.IsLetter(br) {
				hasLetter = true
			}
			end += bw
		}
		if end == tagStart || !hasLetter {
			if end > tagStart {
				i = end
			} else {
				i = tagStart
			}
			continue
		}
		if strings.HasPrefix(text[end:], "://") {
			i = end
			continue
		}
		if overlapsURL(i, end) {
			i = end
			continue
		}
		tag := text[tagStart:end]
		out = append(out, companionapi.TextLink{
			Label: "#" + tag,
			URL:   "https://x.com/hashtag/" + url.PathEscape(tag),
		})
		i = end
	}
	return out
}

func isMobileASCIIAlnumRune(r rune) bool {
	return (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
}

func scanMobileXCashtags(text string, claimed []mobileURLSpan) []companionapi.TextLink {
	var out []companionapi.TextLink
	for i := 0; i < len(text); {
		if text[i] != '$' {
			_, w := utf8.DecodeRuneInString(text[i:])
			if w <= 0 {
				break
			}
			i += w
			continue
		}
		symStart := i + 1
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:i])
			if isMobileASCIIAlnumRune(prev) || unicode.Is(unicode.Latin, prev) || unicode.IsDigit(prev) ||
				prev == '_' || prev == '\\' || prev == '$' || prev == '＄' {
				i = symStart
				continue
			}
			if prev == '/' && (mobileEndsAtSpan(i, claimed) || looksLikeMobileURLPrefixBeforeSlash(text, i-1)) {
				i = symStart
				continue
			}
		}

		pos := symStart
		for pos < len(text) && isMobileASCIILetter(text[pos]) {
			pos++
		}
		baseLen := pos - symStart
		if baseLen == 0 || baseLen > 6 {
			if pos > symStart {
				i = pos
			} else {
				i = symStart
			}
			continue
		}

		end := pos
		if pos < len(text) && text[pos] == '_' {
			subStart := pos + 1
			subPos := subStart
			for subPos < len(text) && isMobileASCIILetter(text[subPos]) {
				subPos++
			}
			subLen := subPos - subStart
			if subLen < 1 || subLen > 2 {
				i = subPos
				continue
			}
			end = subPos
		}

		if end < len(text) {
			next, nw := utf8.DecodeRuneInString(text[end:])
			if isMobileASCIIAlnumRune(next) || unicode.Is(unicode.Latin, next) || unicode.IsDigit(next) ||
				next == '_' || next == '/' || next == '(' || next == '=' || next == '$' || next == '＄' {
				i = end
				continue
			}
			if next == '.' && end+nw < len(text) && isMobileASCIIAlnum(text[end+nw]) {
				i = end
				continue
			}
		}

		if mobileSpanOverlaps(i, end, claimed) {
			i = end
			continue
		}
		sym := text[symStart:end]
		out = append(out, companionapi.TextLink{
			Label: "$" + sym,
			URL:   "https://x.com/search?q=%24" + sym + "&src=cashtag_click",
		})
		i = end
	}
	return out
}

func isValidMobilePairedHashtagInner(inner string) bool {
	if inner == "" || inner != strings.TrimSpace(inner) {
		return false
	}
	runeCount := 0
	hasAlnum := false
	for _, r := range inner {
		if r <= 0x1f || r == 0x7f || r == '\n' || r == '\r' || r == '\t' || r == '#' {
			return false
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasAlnum = true
		}
		runeCount++
	}
	return runeCount >= 1 && runeCount <= 40 && hasAlnum
}

func scanMobilePairedHashtags(text string, claimed []mobileURLSpan, siteID string) ([]companionapi.TextLink, []mobileURLSpan) {
	var out []companionapi.TextLink
	for i := 0; i < len(text); {
		if text[i] != '#' {
			_, w := utf8.DecodeRuneInString(text[i:])
			if w <= 0 {
				break
			}
			i += w
			continue
		}
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:i])
			if isMobileASCIIAlnumRune(prev) || prev == '&' {
				i++
				continue
			}
			if prev == '#' && !mobileEndsAtSpan(i, claimed) {
				i++
				continue
			}
			if prev == '/' && (mobileEndsAtSpan(i, claimed) || looksLikeMobileURLPrefixBeforeSlash(text, i-1)) {
				i++
				continue
			}
		}

		innerStart := i + 1
		// Search for closing '#' on the SAME line only.
		relClose := -1
		for k := innerStart; k < len(text); k++ {
			if text[k] == '\n' || text[k] == '\r' {
				break
			}
			if text[k] == '#' {
				relClose = k - innerStart
				break
			}
		}
		if relClose < 0 {
			i++
			continue
		}
		closeIdx := innerStart + relClose
		end := closeIdx + 1
		inner := text[innerStart:closeIdx]
		if !isValidMobilePairedHashtagInner(inner) || mobileSpanOverlaps(i, end, claimed) {
			if closeIdx > i {
				i = closeIdx
			} else {
				i = end
			}
			continue
		}

		label := text[i:end]
		targetURL := ""
		switch siteID {
		case "weibo":
			queryTopic := inner
			if strings.HasSuffix(inner, "[超话]") {
				base := strings.TrimSpace(strings.TrimSuffix(inner, "[超话]"))
				if base == "" {
					i = closeIdx
					continue
				}
				queryTopic = base
				label = base + "超话"
			}
			targetURL = "https://s.weibo.com/weibo?q=%23" + url.QueryEscape(queryTopic) + "%23"
		case "bilibili":
			targetURL = "https://search.bilibili.com/all?keyword=" + url.QueryEscape(inner)
		default:
			i = end
			continue
		}
		claimed = append(claimed, mobileURLSpan{start: i, end: end, url: targetURL, label: label})
		out = append(out, companionapi.TextLink{Label: label, URL: targetURL})
		i = end
	}
	return out, claimed
}

func isValidMobileWeiboStockInner(inner string) bool {
	if inner == "" || inner != strings.TrimSpace(inner) {
		return false
	}
	runeCount := 0
	hasLetter := false
	for idx, r := range inner {
		if idx == 0 && r >= '0' && r <= '9' {
			return false
		}
		switch r {
		case '\n', '\r', '\t', '$', '，', '。', '！', '？', '；', ',', '.', '!', '?':
			return false
		}
		if r <= 0x1f || r == 0x7f {
			return false
		}
		if unicode.IsLetter(r) {
			hasLetter = true
		}
		runeCount++
	}
	return runeCount >= 2 && runeCount <= 30 && hasLetter
}

func scanMobileWeiboStocks(text string, claimed []mobileURLSpan) ([]companionapi.TextLink, []mobileURLSpan) {
	var out []companionapi.TextLink
	for i := 0; i < len(text); {
		if text[i] != '$' {
			_, w := utf8.DecodeRuneInString(text[i:])
			if w <= 0 {
				break
			}
			i += w
			continue
		}
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:i])
			if isMobileASCIIAlnumRune(prev) || prev == '\\' {
				i++
				continue
			}
			if prev == '$' && !mobileEndsAtSpan(i, claimed) {
				i++
				continue
			}
		}

		innerStart := i + 1
		relClose := -1
		for k := innerStart; k < len(text); k++ {
			if text[k] == '\n' || text[k] == '\r' {
				break
			}
			if text[k] == '$' {
				relClose = k - innerStart
				break
			}
		}
		if relClose < 0 {
			i++
			continue
		}
		closeIdx := innerStart + relClose
		end := closeIdx + 1
		inner := text[innerStart:closeIdx]
		if !isValidMobileWeiboStockInner(inner) || mobileSpanOverlaps(i, end, claimed) {
			if closeIdx > i {
				i = closeIdx
			} else {
				i = end
			}
			continue
		}
		targetURL := "https://s.weibo.com/weibo?q=%24" + url.QueryEscape(inner) + "%24"
		label := text[i:end]
		claimed = append(claimed, mobileURLSpan{start: i, end: end, url: targetURL, label: label})
		out = append(out, companionapi.TextLink{Label: label, URL: targetURL})
		i = end
	}
	return out, claimed
}

func scanMobileWeiboMentions(text string, claimed []mobileURLSpan) []companionapi.TextLink {
	var out []companionapi.TextLink
	for i := 0; i < len(text); {
		r, w := utf8.DecodeRuneInString(text[i:])
		if w <= 0 {
			break
		}
		if r != '@' && r != '＠' {
			i += w
			continue
		}
		nickStart := i + w
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:i])
			if isMobileASCIIAlnumRune(prev) || unicode.Is(unicode.Latin, prev) || unicode.IsDigit(prev) ||
				prev == '.' || prev == '_' || prev == '-' || prev == '+' || prev == '%' || prev == '@' || prev == '＠' || prev == '\\' {
				i = nickStart
				continue
			}
			if prev == '/' && (mobileEndsAtSpan(i, claimed) || looksLikeMobileURLPrefixBeforeSlash(text, i-1)) {
				i = nickStart
				continue
			}
		}

		end := nickStart
		runeCount := 0
		hasLetter := false
		for end < len(text) {
			br, bw := utf8.DecodeRuneInString(text[end:])
			if bw <= 0 || !(unicode.IsLetter(br) || unicode.IsDigit(br) || br == '_' || br == '-') {
				break
			}
			if unicode.IsLetter(br) {
				hasLetter = true
			}
			runeCount++
			end += bw
		}
		if runeCount < 1 || runeCount > 30 || !hasLetter {
			if end > nickStart {
				i = end
			} else {
				i = nickStart
			}
			continue
		}
		if end < len(text) {
			next, nw := utf8.DecodeRuneInString(text[end:])
			if next == '@' || next == '＠' {
				i = end
				continue
			}
			if next == '.' && end+nw < len(text) && isMobileASCIIAlnum(text[end+nw]) {
				i = end
				continue
			}
			if next == '/' && end+nw < len(text) {
				after := text[end+nw]
				if isMobileASCIIAlnum(after) || after == '_' || after == '-' {
					i = end
					continue
				}
			}
		}
		if mobileSpanOverlaps(i, end, claimed) {
			i = end
			continue
		}
		nick := text[nickStart:end]
		out = append(out, companionapi.TextLink{
			Label: "@" + nick,
			URL:   "https://weibo.com/n/" + url.PathEscape(nick),
		})
		i = end
	}
	return out
}

func isMobileBilibiliBase58Byte(b byte) bool {
	return (b >= '1' && b <= '9') ||
		(b >= 'A' && b <= 'H') || (b >= 'J' && b <= 'N') || (b >= 'P' && b <= 'Z') ||
		(b >= 'a' && b <= 'k') || (b >= 'm' && b <= 'z')
}

func isMobileBilibiliRefBoundaryRune(r rune) bool {
	return isMobileASCIIAlnumRune(r) || r == '_' || unicode.Is(unicode.Latin, r) || unicode.IsDigit(r)
}

func scanMobileBilibiliRefs(text string, claimed []mobileURLSpan) []companionapi.TextLink {
	var out []companionapi.TextLink
	for i := 0; i < len(text); {
		b := text[i]
		if b != 'B' && b != 'a' && b != 'A' && b != 'c' && b != 'C' {
			_, w := utf8.DecodeRuneInString(text[i:])
			if w <= 0 {
				break
			}
			i += w
			continue
		}
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:i])
			if isMobileBilibiliRefBoundaryRune(prev) {
				i++
				continue
			}
			if prev == '/' && (mobileEndsAtSpan(i, claimed) || looksLikeMobileURLPrefixBeforeSlash(text, i-1)) {
				i++
				continue
			}
		}

		end := 0
		targetURL := ""
		switch {
		case b == 'B' && i+12 <= len(text) && text[i+1] == 'V' && text[i+2] == '1':
			okBase58 := true
			for k := i + 3; k < i+12; k++ {
				if !isMobileBilibiliBase58Byte(text[k]) {
					okBase58 = false
					break
				}
			}
			if okBase58 {
				end = i + 12
				targetURL = "https://www.bilibili.com/video/" + text[i:end]
			}
		case (b == 'a' || b == 'A') && i+3 <= len(text) && (text[i+1] == 'v' || text[i+1] == 'V') && text[i+2] >= '1' && text[i+2] <= '9':
			pos := i + 2
			for pos < len(text) && text[pos] >= '0' && text[pos] <= '9' {
				pos++
			}
			if dLen := pos - (i + 2); dLen >= 1 && dLen <= 12 {
				end = pos
				targetURL = "https://www.bilibili.com/video/av" + text[i+2:end]
			}
		case (b == 'c' || b == 'C') && i+3 <= len(text) && (text[i+1] == 'v' || text[i+1] == 'V') && text[i+2] >= '1' && text[i+2] <= '9':
			pos := i + 2
			for pos < len(text) && text[pos] >= '0' && text[pos] <= '9' {
				pos++
			}
			if dLen := pos - (i + 2); dLen >= 1 && dLen <= 10 {
				end = pos
				targetURL = "https://www.bilibili.com/read/cv" + text[i+2:end]
			}
		}
		if end <= i {
			i++
			continue
		}
		if end < len(text) {
			next, _ := utf8.DecodeRuneInString(text[end:])
			if isMobileBilibiliRefBoundaryRune(next) {
				i = end
				continue
			}
		}
		if mobileSpanOverlaps(i, end, claimed) {
			i = end
			continue
		}
		out = append(out, companionapi.TextLink{
			Label: text[i:end],
			URL:   targetURL,
		})
		i = end
	}
	return out
}

func scanMobileDouyinHashtags(text string, claimed []mobileURLSpan) []companionapi.TextLink {
	var out []companionapi.TextLink
	for i := 0; i < len(text); {
		if text[i] != '#' {
			_, w := utf8.DecodeRuneInString(text[i:])
			if w <= 0 {
				break
			}
			i += w
			continue
		}
		tagStart := i + 1
		if i > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:i])
			if isMobileASCIIAlnumRune(prev) || prev == '_' || prev == '#' || prev == '＃' || prev == '&' {
				i = tagStart
				continue
			}
			if prev == '/' && (mobileEndsAtSpan(i, claimed) || looksLikeMobileURLPrefixBeforeSlash(text, i-1)) {
				i = tagStart
				continue
			}
		}
		end := tagStart
		runeCount := 0
		hasLetter := false
		for end < len(text) {
			br, bw := utf8.DecodeRuneInString(text[end:])
			if bw <= 0 || !(unicode.IsLetter(br) || unicode.IsDigit(br) || br == '_') {
				break
			}
			if unicode.IsLetter(br) {
				hasLetter = true
			}
			runeCount++
			end += bw
		}
		if runeCount < 1 || runeCount > 40 || !hasLetter {
			if end > tagStart {
				i = end
			} else {
				i = tagStart
			}
			continue
		}
		if strings.HasPrefix(text[end:], "://") || mobileSpanOverlaps(i, end, claimed) {
			i = end
			continue
		}
		tag := text[tagStart:end]
		out = append(out, companionapi.TextLink{
			Label: "#" + tag,
			URL:   "https://www.douyin.com/search/" + url.PathEscape(tag) + "?type=general",
		})
		i = end
	}
	return out
}

func scanMobileURLEnd(s string, start int) int {
	i := start
	sep := strings.Index(s[start:], "://")
	afterAuthority := start
	if sep >= 0 {
		afterAuthority = start + sep + 3
	}
	inPathOrQuery := false
	inNonASCIISeg := false
	var prevRune rune
	for i < len(s) {
		r, w := utf8.DecodeRuneInString(s[i:])
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || r == '"' || r == '\'' || r == '<' || r == '>' || r == '`' || r == '\\' {
			break
		}
		if i >= afterAuthority && (r == '/' || r == '?' || r == '#') {
			inPathOrQuery = true
		}
		if r > 0x7e {
			if (r >= 0xFF00 && r <= 0xFFEF) || unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.IsSpace(r) {
				break
			}
			isCJK := unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
			if isCJK {
				isDelim := prevRune == '/' || prevRune == '?' || prevRune == '&' || prevRune == '=' || prevRune == '#' || prevRune == '_' || prevRune == '-' || prevRune == '%' || prevRune == '+'
				if !inPathOrQuery || (!inNonASCIISeg && !isDelim) {
					break
				}
				inNonASCIISeg = true
			} else if inPathOrQuery {
				inNonASCIISeg = true
			} else {
				break
			}
		} else if r == '/' || r == '?' || r == '&' || r == '=' || r == '#' || r == '_' || r == '-' || r == '%' || r == '+' {
			inNonASCIISeg = false
		}
		prevRune = r
		i += w
	}
	return i
}

func trimMobileTrailingURLPunct(s string, start, end int) (string, int) {
	openParens := 0
	openBrackets := 0
	for i := start; i < end; i++ {
		switch s[i] {
		case '(':
			openParens++
		case ')':
			openParens--
		case '[':
			openBrackets++
		case ']':
			openBrackets--
		}
	}
	cur := end
	for cur > start {
		switch s[cur-1] {
		case '.', ',', ';', ':', '!', '?', '}':
			cur--
		case ')':
			if openParens < 0 {
				openParens++
				cur--
			} else {
				return s[start:cur], cur
			}
		case ']':
			if openBrackets < 0 {
				openBrackets++
				cur--
			} else {
				return s[start:cur], cur
			}
		default:
			return s[start:cur], cur
		}
	}
	return s[start:cur], cur
}

func compactURLDisplay(rawURL string) string {
	s := strings.TrimPrefix(rawURL, "https://")
	s = strings.TrimPrefix(s, "http://")
	s = strings.TrimSuffix(s, "/")
	if len([]rune(s)) > 42 {
		r := []rune(s)
		return string(r[:40]) + "…"
	}
	return s
}

// MediaThumbPath builds the authenticated desktop URL path for a 480px thumbnail.
func MediaThumbPath(itemKey, relPath string) string {
	return MediaGridPath(itemKey, relPath, 1)
}

// GridColumns keeps gallery previews and list tiles on the same cache key.
func GridColumns(count int) int {
	switch count {
	case 1:
		return 1
	case 2, 4:
		return 2
	default:
		return 3
	}
}

func GridEdge(columns int) int {
	if columns >= 3 {
		return 320
	}
	return 480
}

// MediaGridPath requests a smaller preview for narrow grid tiles, including GIFs.
func MediaGridPath(itemKey, relPath string, columns int) string {
	if strings.TrimSpace(itemKey) == "" || strings.TrimSpace(relPath) == "" {
		return ""
	}
	base := companionapi.MediaPath(itemKey, relPath)
	return fmt.Sprintf("%s?w=%d", base, GridEdge(columns))
}

// MediaViewerPath builds the authenticated desktop URL path for the image viewer.
// Uses ?w=2560 by default, or the unmodified original when fullOriginal or gif is true.
func MediaViewerPath(itemKey, relPath string, fullOriginal, gif bool) string {
	if strings.TrimSpace(itemKey) == "" || strings.TrimSpace(relPath) == "" {
		return ""
	}
	base := companionapi.MediaPath(itemKey, relPath)
	if fullOriginal || gif || strings.EqualFold(filepath.Ext(relPath), ".gif") {
		return base
	}
	return base + "?w=2560"
}

// DrawIcon draws additional linear vector icons for home, library, viewer, and player
// matching docs/ui.md §5 icon conventions.
func DrawIcon(c *ui.Context, name string, size float32, col ui.Color, strokeWidth float32) ui.Element {
	if size <= 0 {
		size = 20
	}
	if strokeWidth <= 0 {
		strokeWidth = 1.8
	}
	return ui.Box(c).Size(size, size).Shrink(0).Draw(func(p *ui.Painter, r ui.Rect) {
		PaintIcon(p, r, name, col, strokeWidth)
	})
}

// PaintIcon paints a linear vector icon on a 24x24 grid into r.
func PaintIcon(p *ui.Painter, r ui.Rect, name string, col ui.Color, strokeWidth float32) {
	if strokeWidth <= 0 {
		strokeWidth = 1.8
	}
	s := func(v float32) float32 { return v * r.W / 24.0 }
	x := func(v float32) float32 { return r.X + s(v) }
	y := func(v float32) float32 { return r.Y + s(v) }

	switch name {
	case "close":
		p.StrokePath((&ui.Path{}).MoveTo(x(6), y(6)).LineTo(x(18), y(18)).MoveTo(x(18), y(6)).LineTo(x(6), y(18)), strokeWidth, col)
	case "play":
		p.FillPath((&ui.Path{}).MoveTo(x(7.5), y(5.5)).LineTo(x(19), y(12)).LineTo(x(7.5), y(18.5)).Close(), col)
	case "pause":
		p.Fill(ui.Rect{X: x(6.5), Y: y(5.5), W: s(3.8), H: s(13)}, col, s(1))
		p.Fill(ui.Rect{X: x(13.7), Y: y(5.5), W: s(3.8), H: s(13)}, col, s(1))
	case "more":
		p.Fill(ui.Rect{X: x(4.5), Y: y(10.6), W: s(2.8), H: s(2.8)}, col, s(1.4))
		p.Fill(ui.Rect{X: x(10.6), Y: y(10.6), W: s(2.8), H: s(2.8)}, col, s(1.4))
		p.Fill(ui.Rect{X: x(16.7), Y: y(10.6), W: s(2.8), H: s(2.8)}, col, s(1.4))
	case "filter":
		p.StrokePath((&ui.Path{}).
			MoveTo(x(4), y(7)).LineTo(x(20), y(7)).
			MoveTo(x(7), y(12)).LineTo(x(17), y(12)).
			MoveTo(x(10), y(17)).LineTo(x(14), y(17)), strokeWidth, col)
	case "chevron-left":
		p.StrokePath((&ui.Path{}).MoveTo(x(15), y(5.5)).LineTo(x(8.5), y(12)).LineTo(x(15), y(18.5)), strokeWidth, col)
	case "chevron-right":
		p.StrokePath((&ui.Path{}).MoveTo(x(9), y(5.5)).LineTo(x(15.5), y(12)).LineTo(x(9), y(18.5)), strokeWidth, col)
	case "fullscreen":
		p.StrokePath((&ui.Path{}).
			MoveTo(x(4), y(9)).LineTo(x(4), y(4)).LineTo(x(9), y(4)).
			MoveTo(x(15), y(4)).LineTo(x(20), y(4)).LineTo(x(20), y(9)).
			MoveTo(x(20), y(15)).LineTo(x(20), y(20)).LineTo(x(15), y(20)).
			MoveTo(x(9), y(20)).LineTo(x(4), y(20)).LineTo(x(4), y(15)), strokeWidth, col)
	case "volume":
		p.StrokePath((&ui.Path{}).
			MoveTo(x(4), y(9.5)).LineTo(x(8.5), y(9.5)).LineTo(x(13), y(5.5)).LineTo(x(13), y(18.5)).LineTo(x(8.5), y(14.5)).LineTo(x(4), y(14.5)).Close(), strokeWidth, col)
		p.StrokePath((&ui.Path{}).MoveTo(x(16.5), y(9)).QuadTo(x(19), y(12), x(16.5), y(15)), strokeWidth, col)
	case "volume-mute":
		p.StrokePath((&ui.Path{}).
			MoveTo(x(4), y(9.5)).LineTo(x(8.5), y(9.5)).LineTo(x(13), y(5.5)).LineTo(x(13), y(18.5)).LineTo(x(8.5), y(14.5)).LineTo(x(4), y(14.5)).Close(), strokeWidth, col)
		p.StrokePath((&ui.Path{}).MoveTo(x(16), y(9.5)).LineTo(x(20.5), y(14.5)).MoveTo(x(20.5), y(9.5)).LineTo(x(16), y(14.5)), strokeWidth, col)
	case "external-link":
		p.StrokePath((&ui.Path{}).
			MoveTo(x(14), y(4.5)).LineTo(x(19.5), y(4.5)).LineTo(x(19.5), y(10)).
			MoveTo(x(11), y(13)).LineTo(x(19.5), y(4.5)), strokeWidth, col)
		p.StrokePath((&ui.Path{}).
			MoveTo(x(17), y(13.5)).LineTo(x(17), y(19.5)).LineTo(x(4.5), y(19.5)).LineTo(x(4.5), y(7)).LineTo(x(10.5), y(7)), strokeWidth, col)
	case "video":
		p.StrokePath((&ui.Path{}).MoveTo(x(3.5), y(5.5)).LineTo(x(20.5), y(5.5)).LineTo(x(20.5), y(18.5)).LineTo(x(3.5), y(18.5)).Close(), strokeWidth, col)
		p.FillPath((&ui.Path{}).MoveTo(x(10), y(9)).LineTo(x(15.5), y(12)).LineTo(x(10), y(15)).Close(), col)
	case "image":
		p.StrokePath((&ui.Path{}).MoveTo(x(3.5), y(5)).LineTo(x(20.5), y(5)).LineTo(x(20.5), y(19)).LineTo(x(3.5), y(19)).Close(), strokeWidth, col)
		p.StrokePath((&ui.Path{}).MoveTo(x(4.5), y(17)).LineTo(x(9.5), y(12)).LineTo(x(13), y(15.5)).LineTo(x(16), y(12.5)).LineTo(x(19.5), y(17)), strokeWidth, col)
	case "live":
		p.Fill(ui.Rect{X: x(10.2), Y: y(10.2), W: s(3.6), H: s(3.6)}, col, s(1.8))
		p.StrokePath((&ui.Path{}).MoveTo(x(7.5), y(8)).QuadTo(x(5.2), y(12), x(7.5), y(16)), strokeWidth, col)
		p.StrokePath((&ui.Path{}).MoveTo(x(16.5), y(8)).QuadTo(x(18.8), y(12), x(16.5), y(16)), strokeWidth, col)
	case "list":
		p.StrokePath((&ui.Path{}).
			MoveTo(x(4), y(7)).LineTo(x(20), y(7)).
			MoveTo(x(4), y(12)).LineTo(x(20), y(12)).
			MoveTo(x(4), y(17)).LineTo(x(20), y(17)), strokeWidth, col)
	default:
		theme.PaintIcon(p, r, name, col, strokeWidth)
	}
}
