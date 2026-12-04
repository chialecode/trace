package library

import "strings"

// effectiveItemRawID extracts the canonical raw platform ID for an ItemMetadata,
// preferring RawID and falling back to ID or ItemKey when RawID is unset.
func effectiveItemRawID(meta ItemMetadata) string {
	if raw := strings.TrimSpace(meta.RawID); raw != "" {
		return raw
	}
	if id := strings.TrimSpace(meta.ID); id != "" {
		if idx := strings.LastIndexByte(id, ':'); idx >= 0 {
			return strings.TrimSpace(id[idx+1:])
		}
		return id
	}
	if key := strings.TrimSpace(meta.ItemKey); key != "" {
		if idx := strings.LastIndexByte(key, ':'); idx >= 0 {
			return strings.TrimSpace(key[idx+1:])
		}
		return key
	}
	return ""
}

// IsSyntheticPlaceholderText reports whether text equals one of TRACE's
// synthetic fallback display titles generated for empty-body posts (e.g.
// "X 帖子 <id>", "X 视频 <id>", "微博 <id>", "微博视频 <id>", "抖音作品 <id>",
// "抖音图文 <id>", "抖音视频 <id>"). Such fallbacks are display identifiers,
// never real post body prose.
func IsSyntheticPlaceholderText(siteID, rawID, text string) bool {
	trimmed := strings.TrimSpace(text)
	id := strings.TrimSpace(rawID)
	if trimmed == "" || id == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(siteID)) {
	case "x":
		return trimmed == "X 帖子 "+id || trimmed == "X 视频 "+id
	case "weibo":
		if trimmed == "微博 "+id || trimmed == "微博视频 "+id {
			return true
		}
		if strings.Contains(id, "_") {
			colonID := strings.ReplaceAll(id, "_", ":")
			return trimmed == "微博 "+colonID || trimmed == "微博视频 "+colonID
		}
		if strings.Contains(id, ":") {
			underID := strings.ReplaceAll(id, ":", "_")
			return trimmed == "微博 "+underID || trimmed == "微博视频 "+underID
		}
		return false
	case "douyin":
		return trimmed == "抖音作品 "+id || trimmed == "抖音图文 "+id || trimmed == "抖音视频 "+id
	default:
		return false
	}
}

// EffectiveBodyText returns the real body text of meta, treating legacy
// synthetic placeholder titles erroneously stored in meta.Text (while meta.Desc
// is empty) as "".
func EffectiveBodyText(meta ItemMetadata) string {
	rawID := effectiveItemRawID(meta)
	desc := strings.TrimSpace(meta.Desc)
	text := strings.TrimSpace(meta.Text)
	if desc == "" {
		if IsSyntheticPlaceholderText(meta.Site, rawID, text) {
			return ""
		}
		return text
	}
	if text == "" || IsSyntheticPlaceholderText(meta.Site, rawID, text) {
		return desc
	}
	return text
}

// StripSyntheticPlaceholderBody clears a legacy synthetic placeholder stored in
// meta.Text when meta.Desc is empty. It keeps meta.Title intact for library,
// queue, and confirmation displays and reports whether meta was modified.
func StripSyntheticPlaceholderBody(meta ItemMetadata) (ItemMetadata, bool) {
	if strings.TrimSpace(meta.Desc) != "" {
		return meta, false
	}
	rawID := effectiveItemRawID(meta)
	if !IsSyntheticPlaceholderText(meta.Site, rawID, meta.Text) {
		return meta, false
	}
	out := meta
	out.Text = ""
	return out, true
}

// DedupeVideoRefs deduplicates linked video references (e.g. "video:BV...")
// preserving first-seen order and reports whether any duplicates or empty /
// untrimmed entries were removed.
func DedupeVideoRefs(videos []string) ([]string, bool) {
	if len(videos) == 0 {
		return nil, false
	}
	seen := make(map[string]bool, len(videos))
	out := make([]string, 0, len(videos))
	changed := false
	for _, raw := range videos {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			changed = true
			continue
		}
		key := strings.TrimPrefix(trimmed, "video:")
		if key == "" {
			changed = true
			continue
		}
		if seen[key] {
			changed = true
			continue
		}
		seen[key] = true
		if trimmed != raw {
			changed = true
		}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil, changed
	}
	return out, changed
}
