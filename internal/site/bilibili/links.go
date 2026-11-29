package bilibili

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/chialecode/trace/internal/site"
)

var biliXMLEntityUnescaper = strings.NewReplacer(
	"&amp;", "&",
	"&lt;", "<",
	"&gt;", ">",
	"&quot;", "\"",
	"&#39;", "'",
	"&#x27;", "'",
)

// normalizeBilibiliSafeWebURL normalizes a Bilibili jump_url or web link into a safe
// public HTTP(S) destination URL, rejecting non-HTTP(S) schemes, userinfo credentials,
// control/whitespace/backslash characters, signed/credential query parameters, and
// raw media CDN asset hosts.
func normalizeBilibiliSafeWebURL(raw string) string {
	s := strings.TrimSpace(biliXMLEntityUnescaper.Replace(strings.TrimSpace(raw)))
	if s == "" {
		return ""
	}
	for _, r := range s {
		if r <= 0x1f || r == 0x7f || unicode.IsSpace(r) || r == '\\' {
			return ""
		}
	}
	if hasUnsafeBilibiliLinkMarkers(s) {
		return ""
	}
	if strings.HasPrefix(s, "//") {
		s = "https:" + s
	} else if strings.HasPrefix(s, "/") {
		if !isAllowedBilibiliRelativeWebPath(s) {
			return ""
		}
		s = "https://www.bilibili.com" + s
	}

	u, err := url.Parse(s)
	if err != nil || !u.IsAbs() || u.Host == "" || strings.TrimSpace(u.Hostname()) == "" || u.User != nil {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if isForbiddenBilibiliLinkCDNHost(host) {
		return ""
	}
	if strings.EqualFold(u.Scheme, "http") && shouldUpgradeBilibiliWebHostHTTPS(host) {
		u.Scheme = "https"
	} else {
		u.Scheme = strings.ToLower(u.Scheme)
	}
	u.Fragment = ""
	finalStr := u.String()
	if hasUnsafeBilibiliLinkMarkers(finalStr) {
		return ""
	}
	return finalStr
}

func isAllowedBilibiliRelativeWebPath(p string) bool {
	if strings.HasPrefix(p, "//") || p == "/" || strings.Contains(p, "..") {
		return false
	}
	lower := strings.ToLower(p)
	for _, pref := range []string{
		"/video/", "/read/", "/opus/", "/audio/", "/bangumi/",
		"/cheese/", "/blackboard/", "/v/", "/h5/", "/topic-detail",
	} {
		if strings.HasPrefix(lower, pref) {
			return true
		}
	}
	return false
}

func shouldUpgradeBilibiliWebHostHTTPS(host string) bool {
	return host == "bilibili.com" || strings.HasSuffix(host, ".bilibili.com") ||
		host == "b23.tv" || host == "bili2233.cn" || host == "acg.tv"
}

func isForbiddenBilibiliLinkCDNHost(host string) bool {
	return host == "hdslb.com" || strings.HasSuffix(host, ".hdslb.com") ||
		host == "bilivideo.com" || strings.HasSuffix(host, ".bilivideo.com") ||
		host == "bilivideo.cn" || strings.HasSuffix(host, ".bilivideo.cn") ||
		host == "weibocdn.com" || strings.HasSuffix(host, ".weibocdn.com") ||
		host == "sinaimg.cn" || strings.HasSuffix(host, ".sinaimg.cn") ||
		host == "video.weibo.com" ||
		host == "pbs.twimg.com" ||
		host == "video.twimg.com" || strings.HasSuffix(host, ".video.twimg.com") ||
		host == "video-s.twimg.com" ||
		host == "ton.x.com" || host == "ton.twitter.com" ||
		host == "pscp.tv" || strings.HasSuffix(host, ".pscp.tv") ||
		host == "periscope.tv" || strings.HasSuffix(host, ".periscope.tv") ||
		host == "douyinvod.com" || strings.HasSuffix(host, ".douyinvod.com") ||
		host == "douyinpic.com" || strings.HasSuffix(host, ".douyinpic.com") ||
		host == "byteimg.com" || strings.HasSuffix(host, ".byteimg.com") ||
		host == "ibytedtos.com" || strings.HasSuffix(host, ".ibytedtos.com") ||
		host == "snssdk.com" || strings.HasSuffix(host, ".snssdk.com")
}

func hasUnsafeBilibiliLinkMarkers(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return false
	}
	for _, marker := range []string{
		"sessdata=", "sessdata%3d",
		"bili_jct=", "bili_jct%3d",
		"ac_time_value=", "ac_time_value%3d",
		"w_rid=", "w_rid%3d",
		"upsig=", "upsig%3d",
		"sessionid=", "sessionid%3d",
		"a_bogus=", "x-bogus=", "x-signature=",
		"ssig=", "ssig%3d",
		"expires=", "expires%3d",
		"kid=", "kid%3d",
		"sub=", "sub%3d", "subp=", "subp%3d", "wbpsess=", "xsrf-token=",
		"auth_token=", "auth_token%3d", "ct0=", "ct0%3d",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func cleanBilibiliLinkLabel(raw string) string {
	s := strings.TrimSpace(biliXMLEntityUnescaper.Replace(strings.TrimSpace(raw)))
	if s == "" {
		return ""
	}
	s = strings.Map(func(r rune) rune {
		switch r {
		case '\u200b', '\u200c', '\u200d', '\ufeff':
			return -1
		case '\r', '\n', '\t':
			return ' '
		default:
			return r
		}
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > 120 {
		runes := []rune(s)
		s = string(runes[:120]) + "…"
	}
	return s
}

func firstNonEmptyBili(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func rawDynamicIDString(raw json.RawMessage) string {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return ""
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err == nil {
			s = strings.TrimSpace(s)
			if s == "0" {
				return ""
			}
			return s
		}
		return ""
	}
	var num json.Number
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&num); err == nil {
		s := strings.TrimSpace(num.String())
		if s == "0" {
			return ""
		}
		return s
	}
	return ""
}

func appendUniqueBilibiliLink(links []site.TextLink, seen map[string]bool, label, rawURL string) []site.TextLink {
	cleanURL := normalizeBilibiliSafeWebURL(rawURL)
	if cleanURL == "" {
		return links
	}
	lbl := cleanBilibiliLinkLabel(label)
	if lbl == "" {
		lbl = "网页链接"
	}
	key := lbl + "\x00" + cleanURL
	if seen[key] {
		return links
	}
	seen[key] = true
	return append(links, site.TextLink{
		Label: lbl,
		URL:   cleanURL,
	})
}
