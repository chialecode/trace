package library

import (
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxTextHistoryRevisions bounds ItemMetadata.TextHistory persisted inside item.json.
	MaxTextHistoryRevisions = 20

	maxTextHistoryTitleRunes = 500
	maxTextHistoryDescRunes  = 4000
)

// ItemTextRevision records a historical title and/or description replaced by a
// newer revision (e.g. Bilibili video title/description changes, #294).
// Stored inside item.json while keeping schema version 1; all fields are
// sanitized to contain zero remote URLs, query secrets, or credentials.
type ItemTextRevision struct {
	Title      string `json:"title,omitempty"`
	Desc       string `json:"desc,omitempty"`
	ReplacedAt string `json:"replacedAt,omitempty"`
	Source     string `json:"source,omitempty"`
}

var (
	reTextHistorySchemeURL   = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]{1,15}://[^\s"'<>()\[\]{}]+`)
	reTextHistoryProtoRelURL = regexp.MustCompile(`(?i)(^|[\s(\[])//[^\s"'<>()\[\]{}]+`)
	reTextHistoryExtraSecret = regexp.MustCompile(`(?i)\b(cookie|set-cookie|token|access_key|refresh_token|ac_time_value|dedeuserid|dedeuserid__ckmd5|ttwid|odin_tt|mstoken|sign|auth_key|sid_tt|sid_guard|uid_tt|sessionid_ss)\s*[:=]\s*[^\s;,&"'()<>]+`)
)

// SanitizeTextHistory returns a cleaned, deduplicated slice of ItemTextRevision
// entries capped at MaxTextHistoryRevisions (keeping the most recent revisions)
// with all URLs, CDN hostnames, credentials, and invalid timestamps scrubbed.
func SanitizeTextHistory(revs []ItemTextRevision) []ItemTextRevision {
	if len(revs) == 0 {
		return nil
	}
	out := make([]ItemTextRevision, 0, min(len(revs), MaxTextHistoryRevisions))
	seen := make(map[string]bool, len(revs))
	for _, rev := range revs {
		title := sanitizeTextHistoryValue(rev.Title, maxTextHistoryTitleRunes)
		desc := sanitizeTextHistoryValue(rev.Desc, maxTextHistoryDescRunes)
		if title == "" && desc == "" {
			continue
		}
		replacedAt := sanitizeTextHistoryTimestamp(rev.ReplacedAt)
		source := sanitizeRepairAction(rev.Source)
		dedupeKey := NormalizeComparableHistoryText(title) + "\x00" + NormalizeComparableHistoryText(desc)
		if seen[dedupeKey] {
			continue
		}
		seen[dedupeKey] = true
		out = append(out, ItemTextRevision{
			Title:      title,
			Desc:       desc,
			ReplacedAt: replacedAt,
			Source:     source,
		})
	}
	if len(out) == 0 {
		return nil
	}
	if len(out) > MaxTextHistoryRevisions {
		out = append([]ItemTextRevision(nil), out[len(out)-MaxTextHistoryRevisions:]...)
	}
	return out
}

// MergeTextHistory combines base and extra ItemTextRevision slices in stable
// order, sanitizing, deduplicating, and capping at MaxTextHistoryRevisions.
func MergeTextHistory(base, extra []ItemTextRevision) []ItemTextRevision {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	combined := make([]ItemTextRevision, 0, len(base)+len(extra))
	combined = append(combined, base...)
	combined = append(combined, extra...)
	return SanitizeTextHistory(combined)
}

// NormalizeComparableHistoryText normalizes free text for history comparison
// and deduplication by scrubbing sensitive markers and collapsing whitespace.
func NormalizeComparableHistoryText(s string) string {
	scrubbed := ScrubComparableManifestText(s)
	if scrubbed == "" {
		return ""
	}
	return strings.Join(strings.Fields(scrubbed), " ")
}

// LooksLikeTruncatedTextPrefix reports whether shortText is a truncated snippet
// (e.g. trailing "...", "…", "展开", "全文", "查看全文", or a plain prefix cut)
// of fullText, matching preserveMonotonicText rules.
func LooksLikeTruncatedTextPrefix(shortText, fullText string) bool {
	shortNorm := NormalizeComparableHistoryText(shortText)
	fullNorm := NormalizeComparableHistoryText(fullText)
	if shortNorm == "" || fullNorm == "" {
		return false
	}
	trimmed := strings.TrimSpace(strings.TrimRight(shortNorm, ".…"))
	for _, suf := range []string{"查看全文", "全文", "展开"} {
		trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, suf))
	}
	trimmed = strings.TrimSpace(strings.TrimRight(trimmed, ".…"))
	hasTruncMarker := trimmed != shortNorm
	if hasTruncMarker {
		if len([]rune(fullNorm)) <= len([]rune(trimmed)) {
			return false
		}
	} else if len([]rune(fullNorm)) <= len([]rune(shortNorm)) {
		return false
	}
	if len([]rune(trimmed)) < 4 {
		return false
	}
	return strings.HasPrefix(fullNorm, trimmed)
}

// IsPlaceholderMetadataText reports whether text is empty, redacted, a
// synthetic fallback title, raw ID token, or a site empty-description
// placeholder (such as Bilibili's "-") that must neither overwrite fuller text
// nor enter TextHistory.
func IsPlaceholderMetadataText(siteID, rawID, text string, isDesc bool) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return true
	}
	if strings.EqualFold(trimmed, "[redacted]") {
		return true
	}
	if IsSyntheticPlaceholderText(siteID, rawID, trimmed) {
		return true
	}
	if id := strings.TrimSpace(rawID); id != "" {
		if strings.EqualFold(trimmed, id) ||
			strings.EqualFold(trimmed, "video:"+id) ||
			strings.EqualFold(trimmed, "bilibili:video:"+id) ||
			trimmed == "视频 "+id ||
			trimmed == "B站视频 "+id ||
			trimmed == "哔哩哔哩视频 "+id {
			return true
		}
	}
	if isDesc {
		if trimmed == "-" || trimmed == "暂无简介" || trimmed == "无简介" {
			return true
		}
	}
	return false
}

// RecordTextHistoryOnUpdate updates meta.Title and meta.Desc using monotonic
// preservation rules (honoring preserveMonotonicText):
//   - Empty, placeholder, or truncated-prefix incoming values never overwrite
//     fuller current values and never enter TextHistory.
//   - When current text is empty, placeholder, or a truncated prefix of fuller
//     incoming text, current is upgraded without recording the discarded
//     empty/placeholder/truncated value in TextHistory.
//   - When current Title and/or Desc is genuinely replaced by a materially
//     different incoming value, the replaced old text is appended to
//     meta.TextHistory (sanitized, deduplicated, capped at 20) and current
//     values are updated.
//
// Returns true if meta.Title, meta.Desc, or meta.TextHistory changed.
func RecordTextHistoryOnUpdate(meta *ItemMetadata, newTitle, newDesc, source string, now time.Time) bool {
	if meta == nil {
		return false
	}
	rawID := effectiveItemRawID(*meta)

	nextTitle, replacedTitle, titleChanged := resolveMonotonicTextUpdate(meta.Site, rawID, meta.Title, newTitle, false)
	nextDesc, replacedDesc, descChanged := resolveMonotonicTextUpdate(meta.Site, rawID, meta.Desc, newDesc, true)

	meta.Title = nextTitle
	meta.Desc = nextDesc

	historyChanged := false
	if replacedTitle != "" || replacedDesc != "" {
		cleanOldTitle := sanitizeTextHistoryValue(replacedTitle, maxTextHistoryTitleRunes)
		cleanOldDesc := sanitizeTextHistoryValue(replacedDesc, maxTextHistoryDescRunes)
		if cleanOldTitle != "" || cleanOldDesc != "" {
			ts := ""
			if !now.IsZero() {
				ts = now.UTC().Format(time.RFC3339)
			}
			prev := append([]ItemTextRevision(nil), meta.TextHistory...)
			meta.TextHistory = SanitizeTextHistory(append(meta.TextHistory, ItemTextRevision{
				Title:      cleanOldTitle,
				Desc:       cleanOldDesc,
				ReplacedAt: ts,
				Source:     sanitizeRepairAction(source),
			}))
			if !slices.Equal(prev, meta.TextHistory) {
				historyChanged = true
			}
		}
	}

	return titleChanged || descChanged || historyChanged
}

// AppendBackfilledTextRevision records authentic historical title and/or
// description recovered offline (e.g. from feed_items or history.json) without
// modifying current meta.Title/meta.Desc. Empty, placeholder, truncated-prefix,
// identical-to-current, or already-recorded values are ignored.
func AppendBackfilledTextRevision(meta *ItemMetadata, oldTitle, oldDesc, source string, at time.Time) bool {
	if meta == nil {
		return false
	}
	rawID := effectiveItemRawID(*meta)

	sanitizedCurTitle := sanitizeTextHistoryValue(meta.Title, maxTextHistoryTitleRunes)
	sanitizedCurDesc := sanitizeTextHistoryValue(meta.Desc, maxTextHistoryDescRunes)

	knownTitles := make(map[string]bool, len(meta.TextHistory)+2)
	for _, s := range []string{meta.Title, sanitizedCurTitle} {
		if n := NormalizeComparableHistoryText(s); n != "" {
			knownTitles[n] = true
		}
	}
	knownDescs := make(map[string]bool, len(meta.TextHistory)+2)
	for _, s := range []string{meta.Desc, sanitizedCurDesc} {
		if n := NormalizeComparableHistoryText(s); n != "" {
			knownDescs[n] = true
		}
	}
	for _, rev := range meta.TextHistory {
		for _, s := range []string{rev.Title, sanitizeTextHistoryValue(rev.Title, maxTextHistoryTitleRunes)} {
			if n := NormalizeComparableHistoryText(s); n != "" {
				knownTitles[n] = true
			}
		}
		for _, s := range []string{rev.Desc, sanitizeTextHistoryValue(rev.Desc, maxTextHistoryDescRunes)} {
			if n := NormalizeComparableHistoryText(s); n != "" {
				knownDescs[n] = true
			}
		}
	}

	var candTitle string
	if !IsPlaceholderMetadataText(meta.Site, rawID, oldTitle, false) &&
		!LooksLikeTruncatedTextPrefix(oldTitle, meta.Title) {
		rawNorm := NormalizeComparableHistoryText(oldTitle)
		if rawNorm != "" && !knownTitles[rawNorm] {
			cleaned := sanitizeTextHistoryValue(oldTitle, maxTextHistoryTitleRunes)
			if cleaned != "" &&
				!IsPlaceholderMetadataText(meta.Site, rawID, cleaned, false) &&
				!LooksLikeTruncatedTextPrefix(cleaned, meta.Title) &&
				!LooksLikeTruncatedTextPrefix(cleaned, sanitizedCurTitle) {
				if norm := NormalizeComparableHistoryText(cleaned); norm != "" && !knownTitles[norm] {
					candTitle = cleaned
				}
			}
		}
	}

	var candDesc string
	if !IsPlaceholderMetadataText(meta.Site, rawID, oldDesc, true) &&
		!LooksLikeTruncatedTextPrefix(oldDesc, meta.Desc) {
		rawNorm := NormalizeComparableHistoryText(oldDesc)
		if rawNorm != "" && !knownDescs[rawNorm] {
			cleaned := sanitizeTextHistoryValue(oldDesc, maxTextHistoryDescRunes)
			if cleaned != "" &&
				!IsPlaceholderMetadataText(meta.Site, rawID, cleaned, true) &&
				!LooksLikeTruncatedTextPrefix(cleaned, meta.Desc) &&
				!LooksLikeTruncatedTextPrefix(cleaned, sanitizedCurDesc) {
				if norm := NormalizeComparableHistoryText(cleaned); norm != "" && !knownDescs[norm] {
					candDesc = cleaned
				}
			}
		}
	}

	if candTitle == "" && candDesc == "" {
		return false
	}

	ts := ""
	if !at.IsZero() {
		ts = at.UTC().Format(time.RFC3339)
	}
	before := append([]ItemTextRevision(nil), meta.TextHistory...)
	meta.TextHistory = SanitizeTextHistory(append(meta.TextHistory, ItemTextRevision{
		Title:      candTitle,
		Desc:       candDesc,
		ReplacedAt: ts,
		Source:     sanitizeRepairAction(source),
	}))
	return !slices.Equal(before, meta.TextHistory)
}

func resolveMonotonicTextUpdate(siteID, rawID, current, incoming string, isDesc bool) (nextVal, replacedOld string, changed bool) {
	curTrim := strings.TrimSpace(current)
	inTrim := strings.TrimSpace(incoming)

	// Empty or placeholder incoming values must never overwrite fuller current text
	// and never enter TextHistory.
	if inTrim == "" || IsPlaceholderMetadataText(siteID, rawID, inTrim, isDesc) {
		return current, "", false
	}

	curIsMeaningful := curTrim != "" && !IsPlaceholderMetadataText(siteID, rawID, curTrim, isDesc)
	if !curIsMeaningful {
		// Upgrade empty/placeholder current without recording it in history.
		return incoming, "", current != incoming
	}

	// Honor preserveMonotonicText: truncated incoming prefix never overwrites fuller current.
	if LooksLikeTruncatedTextPrefix(inTrim, curTrim) {
		return current, "", false
	}

	// No substantive change.
	if NormalizeComparableHistoryText(curTrim) == NormalizeComparableHistoryText(inTrim) {
		return current, "", false
	}

	// Upgrade truncated current prefix to fuller incoming text without recording the truncated prefix.
	if LooksLikeTruncatedTextPrefix(curTrim, inTrim) {
		return incoming, "", true
	}

	// Genuine replacement: update to incoming and record the replaced old text.
	return incoming, current, true
}

func sanitizeTextHistoryTimestamp(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 64 {
		return ""
	}
	if hasSignedOrQueryMarkers(trimmed) || isRemoteOrSignedURL(trimmed) || containsXForbiddenTextMarkers(trimmed) {
		return ""
	}
	if t, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	if t, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	return ""
}

func sanitizeTextHistoryValue(raw string, maxRunes int) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = reManifestHeaderSecret.ReplaceAllString(s, " ")
	s = reManifestSecretToken.ReplaceAllString(s, " ")
	s = reTextHistoryExtraSecret.ReplaceAllString(s, " ")
	s = reManifestURLSpan.ReplaceAllString(s, " ")
	s = reTextHistorySchemeURL.ReplaceAllString(s, " ")
	s = reTextHistoryProtoRelURL.ReplaceAllString(s, "$1")
	s = reMissingForbiddenHostSpan.ReplaceAllString(s, " ")

	rawLines := strings.Split(s, "\n")
	cleanedLines := make([]string, 0, len(rawLines))
	blankRun := 0
	for _, line := range rawLines {
		var b strings.Builder
		b.Grow(len(line))
		for _, r := range line {
			if r == '\t' {
				b.WriteByte(' ')
			} else if unicode.IsControl(r) {
				b.WriteByte(' ')
			} else {
				b.WriteRune(r)
			}
		}
		fields := strings.Fields(b.String())
		kept := make([]string, 0, len(fields))
		for _, tok := range fields {
			cleanTok := strings.Trim(tok, "()[]{}<>\"',;")
			lower := strings.ToLower(cleanTok)
			if strings.Contains(lower, "://") ||
				strings.HasPrefix(lower, "//") ||
				hasSignedTokenMarkers(cleanTok) ||
				containsXForbiddenTextMarkers(cleanTok) ||
				strings.Contains(lower, "sessdata") ||
				strings.Contains(lower, "bili_jct") ||
				strings.Contains(lower, "ac_time_value") ||
				strings.Contains(lower, "auth_token") ||
				strings.Contains(lower, "x-csrf-token") ||
				strings.Contains(lower, "ttwid") ||
				strings.Contains(lower, "odin_tt") ||
				strings.Contains(lower, "sinaimg.cn") ||
				strings.Contains(lower, "weibocdn.com") ||
				strings.Contains(lower, "video.weibo.com") ||
				strings.Contains(lower, "douyinvod.com") ||
				strings.Contains(lower, "byteimg.com") ||
				strings.Contains(lower, "hdslb.com") ||
				strings.Contains(lower, "bilivideo.com") ||
				strings.Contains(lower, "bilivideo.cn") ||
				strings.Contains(lower, "twimg.com") {
				continue
			}
			kept = append(kept, tok)
		}
		joined := strings.TrimSpace(strings.Join(kept, " "))
		if joined == "" {
			if len(cleanedLines) > 0 && blankRun == 0 {
				cleanedLines = append(cleanedLines, "")
				blankRun++
			}
			continue
		}
		blankRun = 0
		cleanedLines = append(cleanedLines, joined)
	}
	for len(cleanedLines) > 0 && cleanedLines[len(cleanedLines)-1] == "" {
		cleanedLines = cleanedLines[:len(cleanedLines)-1]
	}
	res := strings.TrimSpace(strings.Join(cleanedLines, "\n"))
	if res == "" {
		return ""
	}
	if maxRunes > 0 && utf8.RuneCountInString(res) > maxRunes {
		res = strings.TrimSpace(string([]rune(res)[:maxRunes])) + "…"
	}
	return res
}
