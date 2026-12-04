package ui

import (
	"strconv"
	"strings"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/subscription"
)

func isPlaceholderDisplayAuthorName(siteID, uid string, mid int64, name string) bool {
	return library.IsPlaceholderAuthorName(siteID, uid, mid, name)
}

func (a *App) subscriptionAuthorIdentity(siteID, uid string, mid int64) (name, face string) {
	normSite := normalizeSiteIDUI(siteID)
	normUID := strings.TrimSpace(uid)
	if normSite == "bilibili" && normUID == "" && mid > 0 {
		normUID = strconv.FormatInt(mid, 10)
	}
	if normSite == "bilibili" && mid <= 0 && normUID != "" {
		if parsed, err := strconv.ParseInt(normUID, 10, 64); err == nil && parsed > 0 {
			mid = parsed
		}
	}
	sub, ok := a.ownerOfAccountInMemory(normSite, normUID, mid)
	if !ok {
		return "", ""
	}
	var matchedAcc *subscription.AccountRef
	for i := range sub.Accounts {
		acc := &sub.Accounts[i]
		if normalizeSiteIDUI(acc.Site) != normSite {
			continue
		}
		if strings.TrimSpace(acc.UID) == normUID {
			matchedAcc = acc
			break
		}
	}
	if matchedAcc != nil {
		if cand := strings.TrimSpace(matchedAcc.Name); !isPlaceholderDisplayAuthorName(normSite, normUID, mid, cand) {
			name = cand
		}
		face = strings.TrimSpace(matchedAcc.Face)
	}
	isLegacySingle := len(sub.Accounts) <= 1
	matchesParentMid := normSite == "bilibili" && mid > 0 && sub.Mid == mid && (sub.Site == "" || normalizeSiteIDUI(sub.Site) == "bilibili")
	if name == "" {
		if matchesParentMid || isLegacySingle {
			if cand := strings.TrimSpace(sub.Uname); !isPlaceholderDisplayAuthorName(normSite, normUID, mid, cand) {
				name = cand
			}
		}
		if name == "" && isLegacySingle {
			if cand := strings.TrimSpace(sub.Name); !isPlaceholderDisplayAuthorName(normSite, normUID, mid, cand) {
				name = cand
			}
		}
	}
	if face == "" && (matchesParentMid || isLegacySingle) {
		face = strings.TrimSpace(sub.Face)
	}
	return name, face
}

func (a *App) resolveDisplayAuthorName(siteID, uid string, mid int64, rawName string, fallbackItem *library.ItemMetadata) string {
	trimmed := strings.TrimSpace(rawName)
	if !isPlaceholderDisplayAuthorName(siteID, uid, mid, trimmed) {
		return trimmed
	}
	if fallbackItem != nil {
		if cand := strings.TrimSpace(fallbackItem.Author.Name); !isPlaceholderDisplayAuthorName(siteID, uid, mid, cand) {
			return cand
		}
	}
	if subName, _ := a.subscriptionAuthorIdentity(siteID, uid, mid); subName != "" {
		return subName
	}
	return trimmed
}

func (a *App) resolveDisplayAuthorFace(siteID, uid string, mid int64, rawFace string, fallbackItem *library.ItemMetadata) string {
	if trimmed := strings.TrimSpace(rawFace); trimmed != "" {
		return trimmed
	}
	if fallbackItem != nil {
		if cand := strings.TrimSpace(fallbackItem.Author.Face); cand != "" {
			return cand
		}
	}
	if _, subFace := a.subscriptionAuthorIdentity(siteID, uid, mid); subFace != "" {
		return subFace
	}
	return ""
}
