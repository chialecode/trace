package library

import "strings"

// SyntheticLocalIDPrefix identifies offline local-imported items that lack a
// real remote source-site identifier (such as Bilibili local video directory
// imports without a real BV/AV ID; DEC-101).
const SyntheticLocalIDPrefix = "legacy_"

// IsSyntheticLocalID reports whether rawID (or a prefixed "kind:rawID" /
// "site:kind:rawID" token) refers to an offline local-imported synthetic ID
// with no corresponding remote source-site entity.
func IsSyntheticLocalID(rawID string) bool {
	s := strings.ToLower(strings.TrimSpace(rawID))
	if idx := strings.LastIndex(s, ":"); idx >= 0 {
		s = strings.TrimSpace(s[idx+1:])
	}
	return strings.HasPrefix(s, SyntheticLocalIDPrefix)
}

// IsSyntheticLocal reports whether m represents an offline local-imported item
// identified by a synthetic legacy_* ID rather than a real source-site ID.
func (m ItemMetadata) IsSyntheticLocal() bool {
	return IsSyntheticLocalID(m.RawID) || IsSyntheticLocalID(m.ID) || IsSyntheticLocalID(m.ItemKey)
}
