package library

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// SanitizeItemMetadata normalizes author fields and strips all signed/expiring URLs
// so offline manifests never persist signed CDN links or credentials.
func SanitizeItemMetadata(meta *ItemMetadata) {
	if meta == nil {
		return
	}
	meta.Site = strings.ToLower(strings.TrimSpace(meta.Site))
	if meta.Site == "" {
		meta.Site = "bilibili"
	}
	if meta.Site == "douyin" && strings.EqualFold(meta.Kind, "note") {
		meta.Kind = "dynamic"
	}
	authorSite := meta.Author.Site
	if authorSite == "" {
		authorSite = meta.Site
	}
	normSite, normUID := NormalizeAuthorUID(authorSite, meta.Author.UID, meta.Author.Mid)
	if meta.Site == "douyin" || meta.Site == "weibo" || meta.Site == "x" {
		meta.Author.Site = meta.Site
	} else if meta.Author.UID != "" || meta.Author.Site != "" {
		meta.Author.Site = normSite
	}
	if normSite == "bilibili" {
		if meta.Author.Mid <= 0 && normUID != "" {
			if n, err := strconv.ParseInt(normUID, 10, 64); err == nil && n > 0 {
				meta.Author.Mid = n
			}
		}
		if meta.Author.UID != "" {
			meta.Author.UID = normUID
		}
	} else {
		meta.Author.UID = normUID
	}

	meta.URL = sanitizeManifestPageURL(meta.URL, meta.Site, meta.Kind, meta.RawID, meta.Live)
	switch meta.Site {
	case "douyin":
		// Douyin image/media CDN URLs carry expiring signatures and are never persisted.
		if isRemoteOrSignedURL(meta.Author.Face) {
			meta.Author.Face = ""
		}
		if meta.Music != nil && isRemoteOrSignedURL(meta.Music.Cover) {
			meta.Music.Cover = ""
		}
		if meta.Music != nil && isRemoteOrSignedURL(meta.Music.File) {
			meta.Music.File = ""
		}
	case "weibo":
		meta.Author.Face = sanitizeWeiboManifestURL(meta.Author.Face)
	case "x":
		meta.Author.Face = sanitizeXManifestURL(meta.Author.Face)
	default:
		meta.Author.Face = stripURLQueryAndFragment(meta.Author.Face)
	}
	for i := range meta.Media {
		switch meta.Site {
		case "douyin", "weibo", "x":
			if isRemoteOrSignedURL(meta.Media[i].Source) || hasSignedOrQueryMarkers(meta.Media[i].Source) {
				meta.Media[i].Source = ""
			}
		default:
			if hasSignedOrQueryMarkers(meta.Media[i].Source) {
				meta.Media[i].Source = ""
			}
		}
	}
	if meta.Live != nil {
		meta.Live.LastSequenceAt = strings.TrimSpace(meta.Live.LastSequenceAt)
		if hasSignedOrQueryMarkers(meta.Live.LastSequenceAt) || isRemoteOrSignedURL(meta.Live.LastSequenceAt) {
			meta.Live.LastSequenceAt = ""
		}
		if len(meta.Live.Incidents) > 0 {
			meta.Live.Incidents = SanitizeLiveIncidents(meta.Live.Incidents)
		}
	}
	if meta.Site == "x" {
		if containsXForbiddenTextMarkers(meta.Title) {
			meta.Title = scrubManifestFreeText(meta.Title)
		}
		if containsXForbiddenTextMarkers(meta.Desc) {
			meta.Desc = scrubManifestFreeText(meta.Desc)
		}
		if containsXForbiddenTextMarkers(meta.Text) {
			meta.Text = scrubManifestFreeText(meta.Text)
		}
	}
	meta.Links = sanitizeItemLinks(meta.Links)
	meta.InReplyTo = sanitizeItemReplyTarget(meta.InReplyTo, meta.Site)
	if len(meta.Thread) > 0 {
		cleaned := make([]ItemThreadPart, 0, len(meta.Thread))
		for _, part := range meta.Thread {
			part.ID = strings.TrimSpace(part.ID)
			part.Text = scrubManifestFreeText(part.Text)
			part.Links = sanitizeItemLinks(part.Links)
			if part.Origin != nil {
				sanitizeItemOriginDepth(part.Origin, meta.Site, 0)
				if isEmptyItemOrigin(part.Origin) {
					part.Origin = nil
				}
			}
			if part.ID == "" && part.Text == "" && len(part.Links) == 0 && len(part.MediaIndexes) == 0 && part.Origin == nil {
				continue
			}
			cleaned = append(cleaned, part)
		}
		meta.Thread = cleaned
	}
	if meta.Card != nil {
		sanitizeItemRichCard(meta.Card)
		if meta.Card.Kind == "" && meta.Card.Label == "" && meta.Card.Title == "" && meta.Card.Desc == "" && meta.Card.URL == "" {
			meta.Card = nil
		}
	}
	meta.Article = sanitizeItemArticle(meta.Article, meta.Site)
	meta.EditHistory = sanitizeItemEditHistory(meta.EditHistory)
	if meta.Origin != nil {
		sanitizeItemOriginDepth(meta.Origin, meta.Site, 0)
	}
	for i := range meta.Parts {
		if len(meta.Parts[i].Chapters) > 0 {
			cleaned := make([]VideoChapter, 0, len(meta.Parts[i].Chapters))
			for _, ch := range meta.Parts[i].Chapters {
				ch.Title = strings.TrimSpace(ch.Title)
				if ch.Title == "" || ch.FromSec < 0 || ch.ToSec <= ch.FromSec {
					continue
				}
				cleaned = append(cleaned, ch)
			}
			if len(cleaned) == 0 {
				meta.Parts[i].Chapters = nil
			} else {
				for j := 1; j < len(cleaned); j++ {
					cur := cleaned[j]
					k := j - 1
					for k >= 0 && (cleaned[k].FromSec > cur.FromSec || (cleaned[k].FromSec == cur.FromSec && cleaned[k].ToSec > cur.ToSec)) {
						cleaned[k+1] = cleaned[k]
						k--
					}
					cleaned[k+1] = cur
				}
				meta.Parts[i].Chapters = cleaned
			}
		}
	}
	sanitizeManifestConflictFields(meta)
}

func sanitizeManifestConflictFields(meta *ItemMetadata) {
	if meta == nil {
		return
	}
	if meta.CacheStandardVersion < 0 {
		meta.CacheStandardVersion = 0
	}
	meta.WeiboNoWMState = sanitizeWeiboNoWMState(meta.Site, meta.WeiboNoWMState)
	if meta.RecheckedStandardVersion < 0 {
		meta.RecheckedStandardVersion = 0
	}
	if meta.SkipAutoRecheckVersion < 0 {
		meta.SkipAutoRecheckVersion = 0
	}
	if !meta.SkipAutoRecheck {
		meta.SkipAutoRecheckVersion = 0
	}
	if meta.RemotePartCount < 0 {
		meta.RemotePartCount = 0
	}
	for i := range meta.Parts {
		if len(meta.Parts[i].Chapters) > 0 {
			meta.Parts[i].ChaptersChecked = true
		}
	}
	meta.RecheckedAt = strings.TrimSpace(meta.RecheckedAt)
	if hasSignedOrQueryMarkers(meta.RecheckedAt) || isRemoteOrSignedURL(meta.RecheckedAt) || containsXForbiddenTextMarkers(meta.RecheckedAt) {
		meta.RecheckedAt = ""
	}
	meta.QualityRecheckedAt = strings.TrimSpace(meta.QualityRecheckedAt)
	if hasSignedOrQueryMarkers(meta.QualityRecheckedAt) || isRemoteOrSignedURL(meta.QualityRecheckedAt) || containsXForbiddenTextMarkers(meta.QualityRecheckedAt) {
		meta.QualityRecheckedAt = ""
	}
	if meta.EditTs < 0 {
		meta.EditTs = 0
	}
	if meta.EditCount < 0 {
		meta.EditCount = 0
	}
	if len(meta.AssetIDs) > 0 {
		cleaned := make([]string, 0, len(meta.AssetIDs))
		for _, raw := range meta.AssetIDs {
			if tok := SanitizeMediaToken(raw); tok != "" {
				cleaned = append(cleaned, tok)
			}
		}
		if len(cleaned) == 0 {
			meta.AssetIDs = nil
		} else {
			meta.AssetIDs = cleaned
		}
	} else {
		meta.AssetIDs = nil
	}
	if canon, ok := ValidateCanonicalItemKey(meta.ArchivedOf); ok {
		selfKey := strings.TrimSpace(meta.ItemKey)
		if selfKey == "" && strings.TrimSpace(meta.Kind) != "" && strings.TrimSpace(meta.ID) != "" {
			selfKey = CanonicalItemKey(meta.Site, meta.Kind, meta.ID)
		}
		if selfKey != "" && strings.EqualFold(canon, selfKey) {
			meta.ArchivedOf = ""
		} else {
			meta.ArchivedOf = canon
		}
	} else {
		meta.ArchivedOf = ""
	}
	if meta.DouyinVideo != nil {
		sanitizeDouyinVideoInfoFields(meta.DouyinVideo)
	}
	for i := range meta.Media {
		if meta.Media[i].FromNestedOrigin {
			meta.Media[i].FromOrigin = true
		}
	}
	for i := range meta.NotePages {
		if meta.NotePages[i].FromNestedOrigin {
			meta.NotePages[i].FromOrigin = true
		}
		meta.NotePages[i].MediaID = SanitizeMediaToken(meta.NotePages[i].MediaID)
		if meta.NotePages[i].CheckedWidth < 0 {
			meta.NotePages[i].CheckedWidth = 0
		}
		if meta.NotePages[i].CheckedHeight < 0 {
			meta.NotePages[i].CheckedHeight = 0
		}
		meta.NotePages[i].CheckedReason = sanitizeWeiboCheckedReason(meta.NotePages[i].CheckedReason)
		meta.NotePages[i].CheckedAt = sanitizeManifestRFC3339(meta.NotePages[i].CheckedAt)
		if meta.NotePages[i].CheckedRetryCount < 0 {
			meta.NotePages[i].CheckedRetryCount = 0
		}
		if !NotePageHasCheckedCeiling(meta.NotePages[i]) {
			meta.NotePages[i].CheckedReason = ""
			meta.NotePages[i].CheckedAt = ""
			meta.NotePages[i].CheckedRetryCount = 0
		} else if meta.NotePages[i].CheckedReason == WeiboCheckedReasonVerifiedCeiling {
			meta.NotePages[i].CheckedRetryCount = 0
		}
		if meta.NotePages[i].VideoInfo != nil {
			sanitizeDouyinVideoInfoFields(meta.NotePages[i].VideoInfo)
		}
	}
	meta.IgnoredMissing = sanitizeMissingRecords(meta.IgnoredMissing)
	meta.RepairRecords = SanitizeRepairRecords(meta.RepairRecords)
	meta.TextHistory = SanitizeTextHistory(meta.TextHistory)
	if !IsMediaIDProtectedSite(meta.Site) || meta.Kind == "live" || meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() {
		meta.NeedsMediaIDBackfill = false
	} else if meta.NeedsMediaIDBackfill && !ItemHasMissingMediaIDs(*meta) {
		meta.NeedsMediaIDBackfill = false
	}
}

// SanitizeRepairRecords returns a cleaned, deduplicated slice of ItemRepairRecord
// entries capped at MaxRepairRecords (keeping the most recent records) with all
// remote URLs, query parameters, CDN hostnames, credentials, and absolute paths
// scrubbed so item.json never leaks sensitive data.
func SanitizeRepairRecords(records []ItemRepairRecord) []ItemRepairRecord {
	if len(records) == 0 {
		return nil
	}
	out := make([]ItemRepairRecord, 0, min(len(records), MaxRepairRecords))
	seen := make(map[string]bool, len(records))
	for _, rec := range records {
		at := strings.TrimSpace(rec.At)
		if hasSignedOrQueryMarkers(at) || isRemoteOrSignedURL(at) || containsXForbiddenTextMarkers(at) {
			at = ""
		}
		action := sanitizeRepairAction(rec.Action)
		relPath := sanitizeMissingRecordItem(rec.Path)
		reason := sanitizeMissingRecordReason(rec.Reason)
		if action == "" && relPath == "" && reason == "" {
			continue
		}
		key := at + "\x00" + action + "\x00" + strings.ToLower(relPath) + "\x00" + reason
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ItemRepairRecord{
			At:     at,
			Action: action,
			Path:   relPath,
			Reason: reason,
		})
	}
	if len(out) == 0 {
		return nil
	}
	if len(out) > MaxRepairRecords {
		out = append([]ItemRepairRecord(nil), out[len(out)-MaxRepairRecords:]...)
	}
	return out
}

// MergeRepairRecords combines base and extra ItemRepairRecord slices in stable
// order, sanitizing, deduplicating, and capping at MaxRepairRecords.
func MergeRepairRecords(base, extra []ItemRepairRecord) []ItemRepairRecord {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	combined := make([]ItemRepairRecord, 0, len(base)+len(extra))
	combined = append(combined, base...)
	combined = append(combined, extra...)
	return SanitizeRepairRecords(combined)
}

func sanitizeRepairAction(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" || len(trimmed) > 64 {
		return ""
	}
	for _, r := range trimmed {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-') {
			return ""
		}
	}
	return trimmed
}

const (
	maxIgnoredMissingRecords = 128
	maxMissingItemRunes      = 160
	maxMissingReasonRunes    = 300
)

var reMissingForbiddenHostSpan = regexp.MustCompile(`(?i)[A-Za-z0-9._-]*\.(?:sinaimg\.cn|weibocdn\.com|video\.weibo\.com|douyinvod\.com|byteimg\.com|hdslb\.com|bilivideo\.com|twimg\.com|pscp\.tv|periscope\.tv)(?:/[^\s"'<>]*)?`)

// SanitizeMissingRecords returns a cleaned, deduplicated slice of MissingRecord
// entries with all remote URLs, query parameters, CDN hostnames, cookies, and
// credential tokens stripped so item.json never leaks sensitive data.
func SanitizeMissingRecords(records []MissingRecord) []MissingRecord {
	return sanitizeMissingRecords(records)
}

// MergeMissingRecords combines base and extra MissingRecord slices after
// sanitizing and deduplicating entries in stable order.
func MergeMissingRecords(base, extra []MissingRecord) []MissingRecord {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	combined := make([]MissingRecord, 0, len(base)+len(extra))
	combined = append(combined, base...)
	combined = append(combined, extra...)
	return sanitizeMissingRecords(combined)
}

func sanitizeMissingRecords(records []MissingRecord) []MissingRecord {
	if len(records) == 0 {
		return nil
	}
	out := make([]MissingRecord, 0, min(len(records), maxIgnoredMissingRecords))
	seen := make(map[string]bool, len(records))
	for _, rec := range records {
		item := sanitizeMissingRecordItem(rec.Item)
		reason := sanitizeMissingRecordReason(rec.Reason)
		if item == "" && reason == "" {
			continue
		}
		key := strings.ToLower(item) + "\x00" + reason
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, MissingRecord{
			Item:   item,
			Reason: reason,
		})
		if len(out) >= maxIgnoredMissingRecords {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeMissingRecordItem(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if isRemoteOrSignedURL(trimmed) || hasSignedOrQueryMarkers(trimmed) || containsXForbiddenTextMarkers(trimmed) {
		return ""
	}
	if strings.Contains(trimmed, "://") || strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "\\\x00?#&=") {
		return ""
	}
	if len(trimmed) >= 2 && trimmed[1] == ':' && ((trimmed[0] >= 'a' && trimmed[0] <= 'z') || (trimmed[0] >= 'A' && trimmed[0] <= 'Z')) {
		return ""
	}
	trimmed = reManifestURLSpan.ReplaceAllString(trimmed, "")
	trimmed = reManifestHeaderSecret.ReplaceAllString(trimmed, "")
	trimmed = reManifestSecretToken.ReplaceAllString(trimmed, "")
	trimmed = reMissingForbiddenHostSpan.ReplaceAllString(trimmed, "")
	lower := strings.ToLower(trimmed)
	for _, forbidden := range []string{
		"sinaimg.cn", "weibocdn.com", "video.weibo.com", "douyinvod", "byteimg",
		"hdslb", "bilivideo", "twimg.com", "pscp.tv", "periscope.tv",
		"cookie", "bearer", "sessdata", "bili_jct", "ac_time_value", "ttwid", "odin_tt", "auth_token", "x-csrf-token",
	} {
		if strings.Contains(lower, forbidden) {
			return ""
		}
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	clean := strings.Join(strings.Fields(b.String()), " ")
	if utf8.RuneCountInString(clean) > maxMissingItemRunes {
		clean = string([]rune(clean)[:maxMissingItemRunes])
	}
	return strings.TrimSpace(clean)
}

func sanitizeMissingRecordReason(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	out := reManifestURLSpan.ReplaceAllString(trimmed, " ")
	out = reManifestHeaderSecret.ReplaceAllString(out, " ")
	out = reManifestSecretToken.ReplaceAllString(out, " ")
	out = reMissingForbiddenHostSpan.ReplaceAllString(out, " ")
	var b strings.Builder
	b.Grow(len(out))
	for _, r := range out {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	fields := strings.Fields(b.String())
	kept := make([]string, 0, len(fields))
	for _, tok := range fields {
		clean := strings.Trim(tok, "()[]{}<>\"',;")
		lower := strings.ToLower(clean)
		if strings.HasPrefix(lower, "http://") ||
			strings.HasPrefix(lower, "https://") ||
			strings.HasPrefix(lower, "//") ||
			strings.Contains(lower, "://") ||
			hasSignedOrQueryMarkers(clean) ||
			containsXForbiddenTextMarkers(clean) ||
			strings.Contains(lower, "cookie") ||
			strings.Contains(lower, "bearer") ||
			strings.Contains(lower, "sessdata") ||
			strings.Contains(lower, "bili_jct") ||
			strings.Contains(lower, "ac_time_value") ||
			strings.Contains(lower, "ttwid") ||
			strings.Contains(lower, "odin_tt") ||
			strings.Contains(lower, "auth_token") ||
			strings.Contains(lower, "x-csrf-token") ||
			strings.Contains(lower, "sinaimg") ||
			strings.Contains(lower, "weibocdn") ||
			strings.Contains(lower, "video.weibo.com") ||
			strings.Contains(lower, "douyinvod") ||
			strings.Contains(lower, "byteimg") ||
			strings.Contains(lower, "hdslb") ||
			strings.Contains(lower, "bilivideo") ||
			strings.Contains(lower, "twimg") ||
			strings.Contains(lower, "pscp.tv") ||
			strings.Contains(lower, "periscope.tv") {
			continue
		}
		if idx := strings.IndexAny(tok, "?#"); idx >= 0 {
			tok = tok[:idx]
		}
		if tok != "" {
			kept = append(kept, tok)
		}
	}
	res := strings.TrimSpace(strings.Join(kept, " "))
	if utf8.RuneCountInString(res) > maxMissingReasonRunes {
		res = string([]rune(res)[:maxMissingReasonRunes]) + "…"
	}
	return res
}

func sanitizeWeiboNoWMState(site, raw string) string {
	if !strings.EqualFold(strings.TrimSpace(site), "weibo") {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case WeiboNoWMStatePending:
		return WeiboNoWMStatePending
	case WeiboNoWMStateChecked:
		return WeiboNoWMStateChecked
	default:
		return ""
	}
}

func sanitizeDouyinOriginalState(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "unavailable":
		return "unavailable"
	default:
		return ""
	}
}

func sanitizeDouyinOriginalStateReason(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case DouyinOriginalReasonPreflightNotBetter:
		return DouyinOriginalReasonPreflightNotBetter
	case DouyinOriginalReasonHTTP403:
		return DouyinOriginalReasonHTTP403
	case DouyinOriginalReasonHTTP404:
		return DouyinOriginalReasonHTTP404
	case DouyinOriginalReasonSchema:
		return DouyinOriginalReasonSchema
	default:
		return ""
	}
}

func sanitizeWeiboCheckedReason(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case WeiboCheckedReasonVerifiedCeiling:
		return WeiboCheckedReasonVerifiedCeiling
	case WeiboCheckedReasonFetchFailed:
		return WeiboCheckedReasonFetchFailed
	default:
		return ""
	}
}

func sanitizeManifestRFC3339(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || hasSignedOrQueryMarkers(trimmed) || isRemoteOrSignedURL(trimmed) || containsXForbiddenTextMarkers(trimmed) {
		return ""
	}
	if _, err := time.Parse(time.RFC3339, trimmed); err != nil {
		return ""
	}
	return trimmed
}

func sanitizeDynamicRange(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" || isRemoteOrSignedURL(raw) || hasSignedOrQueryMarkers(raw) || containsXForbiddenTextMarkers(raw) {
		return ""
	}
	switch lower {
	case "dolby_vision", "dolby vision", "dolby", "dv", "dvh1", "dvhe":
		return "DOLBY_VISION"
	case "hdr10+":
		return "HDR10+"
	case "hdr10":
		return "HDR10"
	case "hlg":
		return "HLG"
	case "hdr", "pq":
		return "HDR"
	default:
		return ""
	}
}

func sanitizeDouyinVideoInfoFields(info *DouyinVideoInfo) {
	if info == nil {
		return
	}
	info.MediaID = SanitizeMediaToken(info.MediaID)
	info.OriginalState = sanitizeDouyinOriginalState(info.OriginalState)
	info.OriginalStateReason = sanitizeDouyinOriginalStateReason(info.OriginalStateReason)
	info.OriginalStateAt = sanitizeManifestRFC3339(info.OriginalStateAt)
	if info.OriginalRetryCount < 0 {
		info.OriginalRetryCount = 0
	}
	if info.OriginalState == "" {
		info.OriginalStateReason = ""
		info.OriginalStateAt = ""
		info.OriginalRetryCount = 0
	} else if info.OriginalStateReason == DouyinOriginalReasonPreflightNotBetter {
		info.OriginalRetryCount = 0
	}
	info.DynamicRange = sanitizeDynamicRange(info.DynamicRange)
	info.CheckedDynamicRange = sanitizeDynamicRange(info.CheckedDynamicRange)
	if info.CheckedWidth < 0 {
		info.CheckedWidth = 0
	}
	if info.CheckedHeight < 0 {
		info.CheckedHeight = 0
	}
	if info.CheckedTier < 0 {
		info.CheckedTier = 0
	}
	if info.CheckedFPS < 0 {
		info.CheckedFPS = 0
	}
	if info.CheckedBitrate < 0 {
		info.CheckedBitrate = 0
	}
	info.CheckedReason = sanitizeWeiboCheckedReason(info.CheckedReason)
	info.CheckedAt = sanitizeManifestRFC3339(info.CheckedAt)
	if info.CheckedRetryCount < 0 {
		info.CheckedRetryCount = 0
	}
	if !DouyinVideoHasCheckedCeiling(info) {
		info.CheckedReason = ""
		info.CheckedAt = ""
		info.CheckedRetryCount = 0
	} else if info.CheckedReason == WeiboCheckedReasonVerifiedCeiling {
		info.CheckedRetryCount = 0
	}
}

// SanitizeMediaToken validates a platform media/asset identifier (e.g. Douyin
// vid/uri token, Weibo pic_id or object_id, X media_key, Bilibili cid/bvid) and
// returns "" if it contains any URL, domain, query string, path separator,
// traversal segment, whitespace, control character, or credential marker.
func SanitizeMediaToken(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 160 {
		return ""
	}
	if isRemoteOrSignedURL(trimmed) || hasSignedOrQueryMarkers(trimmed) || containsXForbiddenTextMarkers(trimmed) {
		return ""
	}
	if strings.Contains(trimmed, "..") || strings.Contains(trimmed, "://") || strings.Contains(trimmed, "::") {
		return ""
	}
	first, last := trimmed[0], trimmed[len(trimmed)-1]
	if first == '.' || first == ':' || last == '.' || last == ':' {
		return ""
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == ':' || c == '.'
		if !ok {
			return ""
		}
	}
	lower := strings.ToLower(trimmed)
	for _, forbidden := range []string{
		".com", ".cn", ".tv", ".net", ".org", ".io",
		"weibocdn", "sinaimg", "twimg", "douyinvod", "byteimg", "hdslb", "bilivideo", "pscp", "periscope",
		"cookie", "bearer", "sessdata", "bili_jct", "sessionid", "auth_token",
	} {
		if strings.Contains(lower, forbidden) {
			return ""
		}
	}
	return trimmed
}

const maxItemOriginNestingDepth = 1

// SanitizeItemReplyTarget scrubs reply context identifiers so item.json never
// persists URLs, query markers, signed tokens, or credentials (DEC-091).
func SanitizeItemReplyTarget(target *ItemReplyTarget, site string) *ItemReplyTarget {
	return sanitizeItemReplyTarget(target, site)
}

func sanitizeItemReplyTarget(target *ItemReplyTarget, site string) *ItemReplyTarget {
	if target == nil {
		return nil
	}
	normSite := strings.ToLower(strings.TrimSpace(site))
	statusID := sanitizeReplyIDToken(target.StatusID, normSite)
	userID := sanitizeReplyUserID(target.UserID, normSite)
	screenName := sanitizeReplyScreenName(target.ScreenName)
	if statusID == "" && userID == "" && screenName == "" {
		return nil
	}
	return &ItemReplyTarget{
		StatusID:   statusID,
		UserID:     userID,
		ScreenName: screenName,
	}
}

func sanitizeReplyIDToken(raw, normSite string) string {
	tok := SanitizeMediaToken(raw)
	if tok == "" {
		return ""
	}
	if normSite == "x" {
		for i := 0; i < len(tok); i++ {
			if tok[i] < '0' || tok[i] > '9' {
				return ""
			}
		}
		trimmed := strings.TrimLeft(tok, "0")
		if trimmed == "" {
			return ""
		}
		if _, err := strconv.ParseUint(trimmed, 10, 64); err != nil {
			return ""
		}
		return trimmed
	}
	return tok
}

func sanitizeReplyUserID(raw, normSite string) string {
	tok := SanitizeMediaToken(raw)
	if tok == "" {
		return ""
	}
	if normSite == "x" {
		return sanitizeReplyIDToken(tok, "x")
	}
	if normSite != "" {
		_, normUID := NormalizeAuthorUID(normSite, tok, 0)
		return SanitizeMediaToken(normUID)
	}
	return tok
}

func sanitizeReplyScreenName(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "@")
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 64 {
		return ""
	}
	if isRemoteOrSignedURL(s) || hasSignedOrQueryMarkers(s) || containsXForbiddenTextMarkers(s) {
		return ""
	}
	if strings.Contains(s, "://") || strings.Contains(s, "..") {
		return ""
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return ""
		}
		switch r {
		case '/', '\\', '?', '#', '&', '=', ':', ';', '\'', '"', '<', '>':
			return ""
		}
	}
	lower := strings.ToLower(s)
	for _, forbidden := range []string{
		".com", ".cn", ".tv", ".net", ".org", ".io",
		"twimg", "weibocdn", "sinaimg", "douyinvod",
	} {
		if strings.Contains(lower, forbidden) {
			return ""
		}
	}
	return s
}

func isEmptyItemOrigin(orig *ItemOrigin) bool {
	if orig == nil {
		return true
	}
	return orig.ID == "" &&
		orig.MblogID == "" &&
		orig.CanonicalURL == "" &&
		orig.Author.UID == "" &&
		orig.Author.UniqueID == "" &&
		orig.Author.Name == "" &&
		orig.PubTs == 0 &&
		orig.Title == "" &&
		orig.Text == "" &&
		len(orig.Links) == 0 &&
		orig.Card == nil &&
		orig.InReplyTo == nil &&
		orig.Origin == nil &&
		!orig.Unavailable &&
		orig.UnavailableReason == "" &&
		!orig.VideoFromOrigin
}

func sanitizeItemOrigin(orig *ItemOrigin, defaultSite string) {
	sanitizeItemOriginDepth(orig, defaultSite, 0)
}

func sanitizeItemOriginDepth(orig *ItemOrigin, defaultSite string, depth int) {
	if orig == nil {
		return
	}
	orig.Site = strings.ToLower(strings.TrimSpace(orig.Site))
	if orig.Site == "" {
		orig.Site = defaultSite
	}
	orig.ID = strings.TrimSpace(orig.ID)
	orig.MblogID = strings.TrimSpace(orig.MblogID)
	orig.Title = scrubManifestFreeText(orig.Title)
	orig.Text = scrubManifestFreeText(orig.Text)
	orig.Links = sanitizeItemLinks(orig.Links)
	orig.UnavailableReason = scrubManifestFreeText(orig.UnavailableReason)
	orig.InReplyTo = sanitizeItemReplyTarget(orig.InReplyTo, orig.Site)

	authorSite := orig.Author.Site
	if authorSite == "" {
		authorSite = orig.Site
	}
	normSite, normUID := NormalizeAuthorUID(authorSite, orig.Author.UID, orig.Author.Mid)
	if orig.Site == "douyin" || orig.Site == "weibo" || orig.Site == "x" {
		orig.Author.Site = orig.Site
	} else if orig.Author.UID != "" || orig.Author.Site != "" {
		orig.Author.Site = normSite
	}
	if normSite == "bilibili" {
		if orig.Author.Mid <= 0 && normUID != "" {
			if n, err := strconv.ParseInt(normUID, 10, 64); err == nil && n > 0 {
				orig.Author.Mid = n
			}
		}
		if orig.Author.UID != "" {
			orig.Author.UID = normUID
		}
	} else {
		orig.Author.UID = normUID
	}
	orig.Author.UniqueID = strings.TrimSpace(orig.Author.UniqueID)
	orig.Author.Name = strings.TrimSpace(orig.Author.Name)
	switch orig.Site {
	case "douyin":
		if isRemoteOrSignedURL(orig.Author.Face) {
			orig.Author.Face = ""
		}
	case "weibo":
		orig.Author.Face = sanitizeWeiboManifestURL(orig.Author.Face)
	case "x":
		orig.Author.Face = sanitizeXManifestURL(orig.Author.Face)
	default:
		orig.Author.Face = stripURLQueryAndFragment(orig.Author.Face)
	}

	if orig.CanonicalURL != "" || orig.ID != "" {
		orig.CanonicalURL = sanitizeManifestPageURL(orig.CanonicalURL, orig.Site, "dynamic", orig.ID, nil)
	}
	if orig.Card != nil {
		sanitizeItemRichCard(orig.Card)
		if orig.Card.Kind == "" && orig.Card.Label == "" && orig.Card.Title == "" && orig.Card.Desc == "" && orig.Card.URL == "" {
			orig.Card = nil
		}
	}
	// Strictly cap nested Origin to 1 level (DEC-091) to prevent recursion/infinite nesting.
	if depth >= maxItemOriginNestingDepth {
		orig.Origin = nil
	} else if orig.Origin != nil {
		sanitizeItemOriginDepth(orig.Origin, orig.Site, depth+1)
		if isEmptyItemOrigin(orig.Origin) {
			orig.Origin = nil
		}
	}
}

func sanitizeItemRichCard(card *ItemRichCard) {
	if card == nil {
		return
	}
	card.Kind = strings.TrimSpace(card.Kind)
	card.Label = strings.TrimSpace(card.Label)
	card.Title = scrubManifestFreeText(card.Title)
	card.Desc = scrubManifestFreeText(card.Desc)
	card.URL = sanitizeRichCardURL(card.URL)
}

const maxArticleBlocksPerManifest = 1000

// SanitizeItemArticle scrubs an article structure so item.json never stores
// remote CDN URLs, query parameters, path traversals, or credential markers (DEC-093).
func SanitizeItemArticle(art *ItemArticle, site string) *ItemArticle {
	return sanitizeItemArticle(art, site)
}

func sanitizeItemArticle(art *ItemArticle, site string) *ItemArticle {
	if art == nil {
		return nil
	}
	normSite := strings.ToLower(strings.TrimSpace(site))
	out := &ItemArticle{
		Title:     scrubManifestFreeText(art.Title),
		CoverRel:  sanitizeArticleRelPath(art.CoverRel),
		PlainText: scrubManifestFreeText(art.PlainText),
	}
	if len(art.Blocks) > 0 {
		blocks := make([]ItemArticleBlock, 0, min(len(art.Blocks), maxArticleBlocksPerManifest))
		for _, blk := range art.Blocks {
			cleanBlk := ItemArticleBlock{
				Type:     normalizeItemArticleBlockType(blk.Type),
				Text:     scrubManifestFreeText(blk.Text),
				Links:    sanitizeItemLinks(blk.Links),
				MediaRel: sanitizeArticleRelPath(blk.MediaRel),
				TweetID:  sanitizeReplyIDToken(blk.TweetID, normSite),
			}
			if cleanBlk.Text == "" && len(cleanBlk.Links) == 0 && cleanBlk.MediaRel == "" && cleanBlk.TweetID == "" {
				continue
			}
			blocks = append(blocks, cleanBlk)
			if len(blocks) >= maxArticleBlocksPerManifest {
				break
			}
		}
		if len(blocks) > 0 {
			out.Blocks = blocks
		}
	}
	if out.Title == "" && out.CoverRel == "" && out.PlainText == "" && len(out.Blocks) == 0 {
		return nil
	}
	return out
}

func normalizeItemArticleBlockType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "header-one", "header-two", "blockquote", "ordered-list-item", "unordered-list-item", "atomic":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "unstyled"
	}
}

func sanitizeArticleRelPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 260 {
		return ""
	}
	if isRemoteOrSignedURL(trimmed) || hasSignedOrQueryMarkers(trimmed) || containsXForbiddenTextMarkers(trimmed) {
		return ""
	}
	if strings.Contains(trimmed, "://") || strings.ContainsAny(trimmed, "\\:\x00?#") {
		return ""
	}
	if strings.HasPrefix(trimmed, "/") {
		return ""
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return ""
		}
	}
	parts := strings.Split(trimmed, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return ""
		}
	}
	clean := cleanManifestRel(trimmed)
	if clean == "" || strings.EqualFold(clean, "item.json") || strings.HasPrefix(clean, "/") || strings.HasPrefix(clean, "../") || clean == ".." {
		return ""
	}
	return clean
}

const (
	maxEditHistoryRevisionsPerManifest = 100
	maxEditRevisionMediaPaths          = 36
)

// SanitizeItemEditHistory scrubs historical post revisions so item.json never
// persists remote URLs, signed query parameters, path traversals, or credential
// markers (DEC-094).
func SanitizeItemEditHistory(revs []ItemEditRevision) []ItemEditRevision {
	return sanitizeItemEditHistory(revs)
}

func sanitizeItemEditHistory(revs []ItemEditRevision) []ItemEditRevision {
	if len(revs) == 0 {
		return nil
	}
	out := make([]ItemEditRevision, 0, min(len(revs), maxEditHistoryRevisionsPerManifest))
	for _, rev := range revs {
		editTs := rev.EditTs
		if editTs < 0 {
			editTs = 0
		}
		text := scrubManifestFreeText(rev.Text)
		links := sanitizeItemLinks(rev.Links)
		var mediaPaths []string
		if len(rev.MediaPaths) > 0 {
			seenPath := make(map[string]bool, len(rev.MediaPaths))
			for _, rawPath := range rev.MediaPaths {
				clean := sanitizeArticleRelPath(rawPath)
				if clean == "" {
					continue
				}
				key := strings.ToLower(clean)
				if seenPath[key] {
					continue
				}
				seenPath[key] = true
				mediaPaths = append(mediaPaths, clean)
				if len(mediaPaths) >= maxEditRevisionMediaPaths {
					break
				}
			}
		}
		if text == "" && len(links) == 0 && len(mediaPaths) == 0 && editTs == 0 {
			continue
		}
		ver := rev.Version
		if ver < 0 {
			ver = 0
		}
		out = append(out, ItemEditRevision{
			Version:    ver,
			EditTs:     editTs,
			Text:       text,
			Links:      links,
			MediaPaths: mediaPaths,
		})
		if len(out) >= maxEditHistoryRevisionsPerManifest {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	for i := range out {
		if out[i].Version <= 0 {
			v := len(out) - i
			if v < 1 {
				v = 1
			}
			out[i].Version = v
		}
	}
	return out
}

const maxItemLinksPerManifest = 64

// SanitizeItemLinks filters and normalizes external hyperlinks to safe HTTP(S)
// destinations, rejecting non-HTTP(S) schemes, userinfo, control characters,
// signed query markers, and forbidden media CDN hosts.
func SanitizeItemLinks(links []ItemLink) []ItemLink {
	return sanitizeItemLinks(links)
}

func sanitizeItemLinks(links []ItemLink) []ItemLink {
	if len(links) == 0 {
		return nil
	}
	out := make([]ItemLink, 0, min(len(links), maxItemLinksPerManifest))
	for _, link := range links {
		cleanURL := sanitizeItemLinkURL(link.URL)
		if cleanURL == "" {
			continue
		}
		label := scrubManifestFreeText(link.Label)
		label = strings.Join(strings.Fields(label), " ")
		if utf8.RuneCountInString(label) > 120 {
			runes := []rune(label)
			label = string(runes[:120]) + "…"
		}
		if label == "" {
			label = "网页链接"
		}
		out = append(out, ItemLink{
			Label: label,
			URL:   cleanURL,
		})
		if len(out) >= maxItemLinksPerManifest {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeItemLinkURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	for _, r := range trimmed {
		if r <= 0x1f || r == 0x7f || unicode.IsSpace(r) || r == '\\' {
			return ""
		}
	}
	clean := sanitizeRichCardURL(trimmed)
	if clean == "" {
		return ""
	}
	u, err := url.Parse(clean)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "sinaimg.cn" || strings.HasSuffix(host, ".sinaimg.cn") || host == "pbs.twimg.com" {
		return ""
	}
	return clean
}

func isForbiddenXMediaHost(host string) bool {
	return host == "video.twimg.com" ||
		host == "video-s.twimg.com" ||
		host == "ton.x.com" ||
		host == "ton.twitter.com" ||
		host == "pscp.tv" || strings.HasSuffix(host, ".pscp.tv") ||
		host == "periscope.tv" || strings.HasSuffix(host, ".periscope.tv")
}

func isForbiddenMediaCDNLinkHost(host string) bool {
	return host == "weibocdn.com" || strings.HasSuffix(host, ".weibocdn.com") ||
		host == "video.weibo.com" ||
		host == "sinaimg.cn" || strings.HasSuffix(host, ".sinaimg.cn") ||
		host == "hdslb.com" || strings.HasSuffix(host, ".hdslb.com") ||
		host == "bilivideo.com" || strings.HasSuffix(host, ".bilivideo.com") ||
		host == "bilivideo.cn" || strings.HasSuffix(host, ".bilivideo.cn") ||
		host == "douyinvod.com" || strings.HasSuffix(host, ".douyinvod.com") ||
		host == "douyinpic.com" || strings.HasSuffix(host, ".douyinpic.com") ||
		host == "byteimg.com" || strings.HasSuffix(host, ".byteimg.com") ||
		host == "ibytedtos.com" || strings.HasSuffix(host, ".ibytedtos.com") ||
		host == "snssdk.com" || strings.HasSuffix(host, ".snssdk.com") ||
		host == "pbs.twimg.com" ||
		isForbiddenXMediaHost(host)
}

func sanitizeRichCardURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || hasSignedTokenMarkers(trimmed) {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if isForbiddenMediaCDNLinkHost(host) {
		return ""
	}
	u.Fragment = ""
	return u.String()
}

var (
	reManifestURLSpan      = regexp.MustCompile(`(?i)https?://[A-Za-z0-9._~:/?#\[\]@!$&'()*+,;=%-]+`)
	reManifestSecretToken  = regexp.MustCompile(`(?i)\b(SUB|SUBP|XSRF-TOKEN|X-XSRF-TOKEN|WBPSESS|SESSDATA|BILI_JCT|SESSIONID|SSIG|EXPIRES|KID|SCF|ALF|SSOLOGINSTATE|SUHB|A_BOGUS|X-BOGUS|X-SIGNATURE|W_RID|UPSIG|AUTH_TOKEN|CT0|KDT|TWID|GUEST_ID|X-CSRF-TOKEN|X-CLIENT-TRANSACTION-ID)\s*=\s*[^\s;,&"'()<>]+`)
	reManifestHeaderSecret = regexp.MustCompile(`(?i)\b(authorization\s*[:=]\s*["']?bearer\s+[^\s;,&"'()<>]+|(?:x-csrf-token|x-client-transaction-id)\s*:\s*[^\s;,&"'()<>]+)`)
)

func containsXForbiddenTextMarkers(s string) bool {
	if hasSignedTokenMarkers(s) {
		return true
	}
	lower := strings.ToLower(s)
	return strings.Contains(lower, "video.twimg.com") ||
		strings.Contains(lower, "video-s.twimg.com") ||
		strings.Contains(lower, "ton.x.com") ||
		strings.Contains(lower, "ton.twitter.com") ||
		strings.Contains(lower, "pscp.tv") ||
		strings.Contains(lower, "periscope.tv")
}

// ScrubComparableManifestText applies the exact free-text URL/token scrubbing
// used when persisting item.json so live remote post text and stored manifest
// text compare identically without false conflicts on scrubbed media/signed URLs.
func ScrubComparableManifestText(raw string) string {
	return scrubManifestFreeText(raw)
}

func scrubManifestFreeText(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return strings.TrimSpace(raw)
	}
	out := reManifestURLSpan.ReplaceAllStringFunc(raw, func(tok string) string {
		trimmed := strings.TrimRight(tok, ".,;:!?)]}\"'")
		suffix := tok[len(trimmed):]
		if u, err := url.Parse(trimmed); err == nil {
			host := strings.ToLower(u.Hostname())
			if host == "weibocdn.com" || strings.HasSuffix(host, ".weibocdn.com") ||
				(host == "video.weibo.com" && strings.EqualFold(u.Path, "/media/play")) ||
				isForbiddenXMediaHost(host) {
				return suffix
			}
		}
		if !hasSignedTokenMarkers(tok) {
			return tok
		}
		clean := stripURLQueryAndFragment(trimmed)
		if clean == "" {
			return suffix
		}
		return clean + suffix
	})
	if hasSignedTokenMarkers(out) {
		out = reManifestHeaderSecret.ReplaceAllString(out, "")
		out = reManifestSecretToken.ReplaceAllString(out, "")
	}
	return strings.TrimSpace(out)
}

func hasSignedTokenMarkers(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	for _, marker := range []string{
		"a_bogus=", "x-bogus=", "x-signature=", "x-expires=",
		"upsig=", "w_rid=", "sessionid=", "sessdata=", "bili_jct=", "ac_time_value=",
		"ssig=", "expires=", "kid=",
		"ssig%3d", "expires%3d", "kid%3d",
		"sub=", "subp=", "xsrf-token=", "x-xsrf-token=", "wbpsess=",
		"sub%3d", "subp%3d", "xsrf-token%3d", "wbpsess%3d",
		"scf=", "alf=", "alc=", "ssologinstate=", "suhb=", "pc_token=", "_t_wm=",
		"auth_token=", "auth_token%3d",
		"ct0=", "ct0%3d",
		"kdt=", "kdt%3d",
		"twid=", "twid%3d",
		"guest_id=", "guest_id%3d",
		"x-csrf-token=", "x-csrf-token%3d", "x-csrf-token:", "x-csrf-token%3a",
		"x-client-transaction-id=", "x-client-transaction-id%3d", "x-client-transaction-id:", "x-client-transaction-id%3a",
		"authorization: bearer", "authorization:bearer", "authorization%3a",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return reManifestHeaderSecret.MatchString(trimmed)
}

// SanitizeLiveIncidents strips any accidental URLs, query parameters, paths, or cookies
// from live recording incidents and enforces MaxLiveIncidentsPerSession.
func SanitizeLiveIncidents(incidents []LiveIncident) []LiveIncident {
	if len(incidents) == 0 {
		return nil
	}
	out := make([]LiveIncident, 0, min(len(incidents), MaxLiveIncidentsPerSession))
	for _, inc := range incidents {
		inc.Kind = strings.TrimSpace(inc.Kind)
		inc.At = strings.TrimSpace(inc.At)
		inc.EndedAt = strings.TrimSpace(inc.EndedAt)
		if inc.Kind == "" {
			continue
		}
		if hasSignedOrQueryMarkers(inc.At) || isRemoteOrSignedURL(inc.At) {
			inc.At = ""
		}
		if hasSignedOrQueryMarkers(inc.EndedAt) || isRemoteOrSignedURL(inc.EndedAt) {
			inc.EndedAt = ""
		}
		if inc.DurationSec < 0 {
			inc.DurationSec = 0
		}
		if inc.LostSegments < 0 {
			inc.LostSegments = 0
		}
		if inc.Count < 1 {
			inc.Count = 1
		}
		inc.Part = sanitizeLiveIncidentPart(inc.Part)
		inc.Reason = SanitizeLiveIncidentText(inc.Reason)
		out = append(out, inc)
		if len(out) >= MaxLiveIncidentsPerSession {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeLiveIncidentPart(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || isRemoteOrSignedURL(trimmed) {
		return ""
	}
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	if idx := strings.LastIndexAny(trimmed, `/\`); idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" || trimmed == "." || trimmed == ".." || hasSignedOrQueryMarkers(trimmed) {
		return ""
	}
	return trimmed
}

// SanitizeLiveIncidentText removes any URLs, query strings, or credential markers from incident text.
func SanitizeLiveIncidentText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	fields := strings.Fields(trimmed)
	kept := make([]string, 0, len(fields))
	for _, tok := range fields {
		clean := strings.Trim(tok, "()[]{}<>\"',;")
		lower := strings.ToLower(clean)
		if strings.HasPrefix(lower, "http://") ||
			strings.HasPrefix(lower, "https://") ||
			strings.HasPrefix(lower, "//") ||
			strings.Contains(lower, "://") ||
			hasSignedOrQueryMarkers(clean) ||
			strings.Contains(lower, "cookie") ||
			strings.Contains(lower, "bili_jct") ||
			strings.Contains(lower, "ac_time_value") ||
			strings.Contains(lower, "ttwid") ||
			strings.Contains(lower, "odin_tt") ||
			strings.Contains(lower, "auth_token") ||
			strings.Contains(lower, "x-csrf-token") {
			continue
		}
		if idx := strings.IndexAny(tok, "?#"); idx >= 0 {
			tok = tok[:idx]
		}
		if tok != "" {
			kept = append(kept, tok)
		}
	}
	return strings.TrimSpace(strings.Join(kept, " "))
}

func hasSignedOrQueryMarkers(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	if strings.ContainsAny(trimmed, "?#") {
		return true
	}
	return hasSignedTokenMarkers(trimmed)
}

func isRemoteOrSignedURL(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "//") {
		return true
	}
	return hasSignedOrQueryMarkers(trimmed)
}

func sanitizeWeiboManifestURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	for _, signedMarker := range []string{
		"ssig=", "expires=", "kid=",
		"ssig%3d", "expires%3d", "kid%3d",
		"sub=", "subp=", "xsrf-token=", "wbpsess=",
		"sub%3d", "subp%3d", "xsrf-token%3d", "wbpsess%3d",
	} {
		if strings.Contains(lower, signedMarker) {
			return ""
		}
	}
	clean := stripURLQueryAndFragment(trimmed)
	if clean == "" || hasSignedOrQueryMarkers(clean) {
		return ""
	}
	if u, err := url.Parse(clean); err == nil {
		host := strings.ToLower(u.Hostname())
		if host == "weibocdn.com" || strings.HasSuffix(host, ".weibocdn.com") || host == "video.weibo.com" {
			return ""
		}
	}
	return clean
}

// sanitizeXManifestURL allows only clean public pbs.twimg.com image/avatar URLs
// (optionally with public format/name parameters) and strips all video, private,
// or signed URLs per x.md §15.1 #12.
func sanitizeXManifestURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || hasSignedTokenMarkers(trimmed) {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil {
		return ""
	}
	if port := u.Port(); port != "" && port != "443" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "pbs.twimg.com" {
		return ""
	}
	if u.RawQuery != "" {
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return ""
		}
		cleanQ := url.Values{}
		for k, vals := range q {
			if len(vals) != 1 {
				return ""
			}
			v := strings.TrimSpace(vals[0])
			switch k {
			case "format":
				if !isCleanASCIIToken(v, 1, 8, false) {
					return ""
				}
				cleanQ.Set("format", v)
			case "name":
				if !isCleanASCIIToken(v, 1, 16, true) {
					return ""
				}
				cleanQ.Set("name", v)
			default:
				return ""
			}
		}
		u.RawQuery = cleanQ.Encode()
	}
	u.Fragment = ""
	return u.String()
}

func isCleanASCIIToken(s string, minLen, maxLen int, allowUnderscore bool) bool {
	if len(s) < minLen || len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || (allowUnderscore && c == '_')
		if !ok {
			return false
		}
	}
	return true
}

func stripURLQueryAndFragment(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		return u.String()
	}
	if isRemoteOrSignedURL(trimmed) {
		return ""
	}
	return trimmed
}

func sanitizeManifestPageURL(rawURL, site, kind, rawID string, live *LiveRecordingInfo) string {
	clean := stripURLQueryAndFragment(rawURL)
	if hasSignedOrQueryMarkers(clean) {
		clean = ""
	}
	if clean != "" && site == "x" {
		if u, err := url.Parse(clean); err == nil {
			host := strings.ToLower(u.Hostname())
			if host == "pbs.twimg.com" || isForbiddenXMediaHost(host) {
				clean = ""
			}
		}
	}
	if clean != "" {
		return clean
	}
	if rawID == "" {
		return ""
	}
	switch site {
	case "douyin":
		switch kind {
		case "video":
			return "https://www.douyin.com/video/" + rawID
		case "dynamic":
			return "https://www.douyin.com/note/" + rawID
		case "live":
			if live != nil && strings.TrimSpace(live.WebRID) != "" {
				return "https://live.douyin.com/" + strings.TrimSpace(live.WebRID)
			}
			return "https://live.douyin.com/" + rawID
		}
	case "weibo":
		switch kind {
		case "dynamic":
			return "https://weibo.com/detail/" + rawID
		case "video":
			return "https://weibo.com/tv/show/" + strings.Replace(rawID, "1034_", "1034:", 1)
		case "live":
			return "https://weibo.com/l/wblive/p/show/" + strings.TrimPrefix(rawID, "live:")
		}
	case "x":
		return "https://x.com/i/web/status/" + rawID
	}
	return ""
}
