package service

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/subscription"
)

type localAuthorIdentity struct {
	name string
	face string
}

func buildLocalAuthorResolver(subs []subscription.Subscription) func(siteID string, mid int64, authorUID string) (name, face string) {
	biliByUID := make(map[int64]localAuthorIdentity, len(subs))
	merge := func(uid int64, name, face string) {
		if uid <= 0 {
			return
		}
		name = strings.TrimSpace(name)
		if library.IsPlaceholderBilibiliAuthorName(name, uid) {
			name = ""
		}
		face = strings.TrimSpace(face)
		cur := biliByUID[uid]
		if cur.name == "" && name != "" {
			cur.name = name
		}
		if cur.face == "" && face != "" {
			cur.face = face
		}
		if cur.name != "" || cur.face != "" {
			biliByUID[uid] = cur
		}
	}

	for _, s := range subs {
		isLegacySingle := len(s.Accounts) <= 1
		for i := range s.Accounts {
			acc := &s.Accounts[i]
			accSite := strings.ToLower(strings.TrimSpace(acc.Site))
			if accSite != "" && accSite != string(site.Bilibili) {
				continue
			}
			uid, err := strconv.ParseInt(strings.TrimSpace(acc.UID), 10, 64)
			if err != nil || uid <= 0 {
				continue
			}
			name := strings.TrimSpace(acc.Name)
			if library.IsPlaceholderBilibiliAuthorName(name, uid) {
				name = ""
			}
			face := strings.TrimSpace(acc.Face)
			matchesParentMid := s.Mid == uid && (s.Site == "" || strings.EqualFold(strings.TrimSpace(s.Site), string(site.Bilibili)))
			if name == "" && (matchesParentMid || isLegacySingle) {
				name = strings.TrimSpace(s.Uname)
				if library.IsPlaceholderBilibiliAuthorName(name, uid) {
					name = ""
				}
			}
			if name == "" && isLegacySingle {
				name = strings.TrimSpace(s.Name)
				if library.IsPlaceholderBilibiliAuthorName(name, uid) {
					name = ""
				}
			}
			if face == "" && (matchesParentMid || isLegacySingle) {
				face = strings.TrimSpace(s.Face)
			}
			merge(uid, name, face)
		}
		if s.Mid > 0 && (s.Site == "" || strings.EqualFold(strings.TrimSpace(s.Site), string(site.Bilibili))) {
			name := strings.TrimSpace(s.Uname)
			if library.IsPlaceholderBilibiliAuthorName(name, s.Mid) {
				name = ""
			}
			if name == "" && isLegacySingle {
				name = strings.TrimSpace(s.Name)
				if library.IsPlaceholderBilibiliAuthorName(name, s.Mid) {
					name = ""
				}
			}
			merge(s.Mid, name, strings.TrimSpace(s.Face))
		}
	}

	return func(siteID string, mid int64, authorUID string) (string, string) {
		normSite := strings.ToLower(strings.TrimSpace(siteID))
		if normSite != "" && normSite != string(site.Bilibili) {
			return "", ""
		}
		if mid <= 0 && strings.TrimSpace(authorUID) != "" {
			if parsed, err := strconv.ParseInt(strings.TrimSpace(authorUID), 10, 64); err == nil && parsed > 0 {
				mid = parsed
			}
		}
		if mid <= 0 {
			return "", ""
		}
		id := biliByUID[mid]
		return id.name, id.face
	}
}

// RepairPlaceholderAuthorNames replaces persisted Bilibili placeholder author
// names (empty or "UID <mid>") in non-recording library items and feed rows
// using local subscription and library metadata. Zero network requests are made.
func (b *Backend) RepairPlaceholderAuthorNames() (int, error) {
	if b == nil || b.lib == nil {
		return 0, nil
	}
	var subs []subscription.Subscription
	if b.subs != nil {
		if list, err := b.subs.List(); err == nil {
			subs = list
		}
	}
	resolve := buildLocalAuthorResolver(subs)
	repaired, err := b.lib.RepairPlaceholderAuthorNames(resolve)
	if err != nil {
		return repaired, err
	}
	if repaired > 0 {
		b.logInfo(fmt.Sprintf("repaired placeholder author names: count=%d", repaired))
		if b.events != nil {
			b.events.Publish(EventLibraryChanged, "author_repaired")
		}
	}
	return repaired, nil
}

func (b *Backend) repairPlaceholderAuthorNamesAsync() {
	b.goBg(func(ctx context.Context) {
		if ctx.Err() != nil {
			return
		}
		if _, err := b.RepairPlaceholderAuthorNames(); err != nil {
			b.logError("repairPlaceholderAuthorNames", err)
		}
	})
}
