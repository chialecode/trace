package ui

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/chialecode/trace/internal/library"
)

func isSafeURLPathSegment(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 256 || s == "." || s == ".." {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_' || ch == '-' || ch == '.' {
			continue
		}
		return false
	}
	return true
}

func bilibiliSpaceURL(mid int64) (string, bool) {
	if mid <= 0 {
		return "", false
	}
	return ValidateSafeJumpURL(fmt.Sprintf("https://space.bilibili.com/%d", mid))
}

func bilibiliLiveRoomURL(roomID int64, raw string) (string, bool) {
	if roomID > 0 {
		return ValidateSafeJumpURL(fmt.Sprintf("https://live.bilibili.com/%d", roomID))
	}
	seg := strings.TrimSpace(raw)
	if !isSafeURLPathSegment(seg) {
		return "", false
	}
	if n, err := strconv.ParseInt(seg, 10, 64); err != nil || n <= 0 {
		return "", false
	}
	return ValidateSafeJumpURL("https://live.bilibili.com/" + seg)
}

func douyinUserURL(secUID string) (string, bool) {
	seg := strings.TrimSpace(secUID)
	if !isSafeURLPathSegment(seg) {
		return "", false
	}
	return ValidateSafeJumpURL("https://www.douyin.com/user/" + seg)
}

func douyinMusicURL(musicID string) (string, bool) {
	seg := strings.TrimSpace(musicID)
	if !isSafeURLPathSegment(seg) {
		return "", false
	}
	return ValidateSafeJumpURL("https://www.douyin.com/music/" + seg)
}

func douyinLiveRoomURL(webRID string) (string, bool) {
	seg := strings.TrimSpace(webRID)
	if !isSafeURLPathSegment(seg) {
		return "", false
	}
	return ValidateSafeJumpURL("https://live.douyin.com/" + seg)
}

func weiboUserURL(uid string) (string, bool) {
	seg := strings.TrimSpace(uid)
	if !isSafeURLPathSegment(seg) {
		return "", false
	}
	return ValidateSafeJumpURL("https://weibo.com/u/" + seg)
}

func weiboPostURL(canonicalURL, mid string) (string, bool) {
	if clean, ok := ValidateSafeJumpURL(canonicalURL); ok {
		return clean, true
	}
	seg := strings.TrimSpace(mid)
	if !isSafeURLPathSegment(seg) {
		return "", false
	}
	return ValidateSafeJumpURL("https://weibo.com/detail/" + seg)
}

func xStatusURL(canonicalURL, handle, statusID string) (string, bool) {
	if clean, ok := ValidateSafeJumpURL(canonicalURL); ok {
		return clean, true
	}
	sid := strings.TrimSpace(statusID)
	if !isSafeURLPathSegment(sid) {
		return "", false
	}
	if h, ok := IsValidXHandle(handle); ok {
		return ValidateSafeJumpURL("https://x.com/" + h + "/status/" + sid)
	}
	return ValidateSafeJumpURL("https://x.com/i/web/status/" + sid)
}

func xReplyStatusURL(target *library.ItemReplyTarget) (string, bool) {
	if target == nil {
		return "", false
	}
	return xStatusURL("", target.ScreenName, target.StatusID)
}

func offlineAuthorBrowserURL(siteID, uid, handle string, mid int64) (string, bool) {
	switch normalizeSiteIDUI(siteID) {
	case "bilibili":
		if mid <= 0 {
			mid = parseBilibiliMidUI("bilibili", uid)
		}
		return bilibiliSpaceURL(mid)
	case "douyin":
		return douyinUserURL(uid)
	case "weibo":
		return weiboUserURL(uid)
	case "x":
		return xProfileURLFromHandle(handle)
	default:
		return "", false
	}
}

func originPostBrowserURL(siteID, canonicalURL, postID, authorHandle string) (string, bool) {
	if clean, ok := ValidateSafeJumpURL(canonicalURL); ok {
		return clean, true
	}
	seg := strings.TrimSpace(postID)
	if !isSafeURLPathSegment(seg) {
		return "", false
	}
	switch normalizeSiteIDUI(siteID) {
	case "x":
		return xStatusURL("", authorHandle, seg)
	case "weibo":
		return weiboPostURL("", seg)
	case "bilibili":
		if strings.HasPrefix(strings.ToUpper(seg), "BV1") {
			return ValidateSafeJumpURL("https://www.bilibili.com/video/" + seg)
		}
		return ValidateSafeJumpURL("https://t.bilibili.com/" + seg)
	case "douyin":
		return ValidateSafeJumpURL("https://www.douyin.com/video/" + seg)
	default:
		return "", false
	}
}
