// Package social recognizes public profile URLs for the desktop and mobile UIs.
package social

import (
	"net/url"
	"regexp"
	"strings"
)

var slug = regexp.MustCompile("^[a-zA-Z0-9_][-a-zA-Z0-9_.]{0,127}$")
var numericID = regexp.MustCompile("^[0-9]{1,32}$")
var locale = regexp.MustCompile("^[a-zA-Z]{2}(-[a-zA-Z]{2})?$")

// Source returns a canonical HTTPS page for a supported aggregator. Never
// forward query parameters, credentials or an arbitrary host to the fetcher.
func Source(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawPath != "" {
		return ""
	}
	host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	path := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/")
	parts := strings.Split(path, "/")
	switch host {
	case "lit.link":
		if len(parts) == 2 && locale.MatchString(parts[0]) {
			parts = parts[1:]
		}
	case "linktr.ee", "link3.cc", "beacons.ai", "bio.site", "linkin.bio", "solo.to", "taplink.cc", "lnk.bio", "potofu.me":
	default:
		return ""
	}
	if len(parts) != 1 || !slug.MatchString(parts[0]) {
		return ""
	}
	return "https://" + host + "/" + path
}

// Profile extracts only account paths. Strip tracking and other query data
// before a result can enter the cache or be opened from a social icon.
func Profile(raw string) (platform, address string) {
	if len(raw) > 2048 {
		return "", ""
	}
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", ""
	}
	host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	path := strings.Trim(u.Path, "/")
	parts := strings.Split(path, "/")
	name := parts[len(parts)-1]
	if !slug.MatchString(strings.TrimPrefix(name, "@")) {
		return "", ""
	}
	if (host == "facebook.com" || host == "m.facebook.com") && path == "profile.php" {
		if id := u.Query().Get("id"); numericID.MatchString(id) {
			return "Facebook", "https://facebook.com/profile.php?id=" + id
		}
	}
	switch strings.ToLower(name) {
	case "home", "login", "signup", "register", "share", "sharer", "sharer.php", "intent", "explore", "hashtag", "stories", "reel", "reels", "shorts", "p", "watch", "feed", "search", "privacy", "settings", "about", "help", "i", "accounts", "channel", "profile.php", "linktree", "linktr.ee", "lit.link", "link3.cc", "beacons.ai":
		return "", ""
	}
	switch host {
	case "instagram.com":
		platform = "Instagram"
	case "facebook.com", "m.facebook.com", "fb.com":
		platform = "Facebook"
		host = "facebook.com"
	case "x.com", "twitter.com":
		platform = "X"
		host = "x.com"
	case "youtube.com", "m.youtube.com":
		if !(len(parts) == 1 && strings.HasPrefix(name, "@") || len(parts) == 2 && (parts[0] == "channel" || parts[0] == "c" || parts[0] == "user")) {
			return "", ""
		}
		return "YouTube", "https://youtube.com/" + path
	case "threads.net", "threads.com":
		platform = "Threads"
	case "tiktok.com":
		platform = "TikTok"
	case "twitch.tv":
		platform = "Twitch"
	case "t.me":
		platform = "Telegram"
	case "space.bilibili.com":
		if !numericID.MatchString(name) {
			return "", ""
		}
		platform = "哔哩哔哩"
	case "bsky.app":
		if len(parts) == 2 && parts[0] == "profile" {
			return "Bluesky", "https://bsky.app/" + path
		}
		return "", ""
	default:
		return "", ""
	}
	if len(parts) != 1 || strings.HasPrefix(name, "@") != (platform == "TikTok" || platform == "Threads") {
		return "", ""
	}
	return platform, "https://" + host + "/" + name
}
