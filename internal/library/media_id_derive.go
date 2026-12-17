package library

import (
	"encoding/json"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
)

// XDerivedMediaIDPrefix tags media IDs derived offline from X CDN URLs
// (pbs.twimg.com/media/<token> or tweet_video(_thumb)/<token>) whose token
// namespace differs from GraphQL MediaKey ("3_<id>" / "16_<id>"). Site-aware
// comparison (MediaIDsMatch / MediaIDsConflict) resolves this prefix against
// remote X URLs without false conflicts or missed swaps (#295).
const XDerivedMediaIDPrefix = "xmedia:"

const maxRawItemJSONBytesForDerive = 4 * 1024 * 1024

var genericMediaFilenameStems = map[string]bool{
	"cover":       true,
	"thumb":       true,
	"thumbnail":   true,
	"image":       true,
	"photo":       true,
	"avatar":      true,
	"face":        true,
	"default":     true,
	"video":       true,
	"poster":      true,
	"placeholder": true,
	"unknown":     true,
	"index":       true,
}

// IsMediaIDProtectedSite reports whether site uses media-ID verification for
// conflict detection and missing-ID protection (Douyin, Weibo, X).
func IsMediaIDProtectedSite(site string) bool {
	switch strings.ToLower(strings.TrimSpace(site)) {
	case "douyin", "weibo", "x":
		return true
	default:
		return false
	}
}

// IsDerivedXURLMediaID reports whether id is an offline URL-derived X media
// token (prefixed with XDerivedMediaIDPrefix).
func IsDerivedXURLMediaID(id string) bool {
	return strings.HasPrefix(SanitizeMediaToken(id), XDerivedMediaIDPrefix)
}

// SingleVideoMediaID returns the sanitized media ID for a single-video item
// (Douyin/Weibo/X), checking DouyinVideo.MediaID first and falling back to
// AssetIDs[0] when NotePages is empty.
func SingleVideoMediaID(meta ItemMetadata) string {
	if meta.DouyinVideo != nil {
		if tok := SanitizeMediaToken(meta.DouyinVideo.MediaID); tok != "" {
			return tok
		}
	}
	if len(meta.NotePages) == 0 && len(meta.AssetIDs) == 1 {
		return SanitizeMediaToken(meta.AssetIDs[0])
	}
	return ""
}

// NotePageMediaID returns the sanitized media ID for NotePages[idx], checking
// NotePages[idx].MediaID, VideoInfo.MediaID, and (when AssetIDs aligns 1:1 with
// NotePages) AssetIDs[idx].
func NotePageMediaID(meta ItemMetadata, idx int) string {
	if idx < 0 || idx >= len(meta.NotePages) {
		return ""
	}
	pg := meta.NotePages[idx]
	if tok := SanitizeMediaToken(pg.MediaID); tok != "" {
		return tok
	}
	if pg.VideoInfo != nil {
		if tok := SanitizeMediaToken(pg.VideoInfo.MediaID); tok != "" {
			return tok
		}
	}
	if len(meta.AssetIDs) == len(meta.NotePages) && idx < len(meta.AssetIDs) {
		return SanitizeMediaToken(meta.AssetIDs[idx])
	}
	return ""
}

// ItemHasMissingMediaIDs reports whether a Douyin/Weibo/X item has at least one
// cached media slot (single video, multi-page image/video/motion, or legacy
// primary media entry) that still lacks a sanitized media ID.
func ItemHasMissingMediaIDs(meta ItemMetadata) bool {
	if !IsMediaIDProtectedSite(meta.Site) || meta.Kind == "live" || meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() {
		return false
	}
	if meta.DouyinVideo != nil && strings.TrimSpace(meta.DouyinVideo.File) != "" {
		if SingleVideoMediaID(meta) == "" {
			return true
		}
	}
	if len(meta.NotePages) > 0 {
		for i, pg := range meta.NotePages {
			hasFile := strings.TrimSpace(pg.Image) != "" || strings.TrimSpace(pg.Video) != "" || strings.TrimSpace(pg.Motion) != ""
			if !hasFile {
				continue
			}
			if NotePageMediaID(meta, i) == "" {
				return true
			}
		}
		return false
	}
	if meta.DouyinVideo != nil && strings.TrimSpace(meta.DouyinVideo.File) != "" {
		return false
	}
	primaryCount := 0
	for _, mf := range meta.Media {
		if (mf.Role == "image" || mf.Role == "video" || mf.Role == "motion") && strings.TrimSpace(mf.Path) != "" {
			primaryCount++
		}
	}
	if primaryCount == 0 {
		return false
	}
	validAssets := 0
	for _, raw := range meta.AssetIDs {
		if SanitizeMediaToken(raw) != "" {
			validAssets++
		}
	}
	return validAssets < primaryCount
}

// ExtractRawMediaSources extracts Media[].Path -> Media[].Source pairs from raw
// item.json bytes BEFORE ParseItemMetadata/SanitizeItemMetadata strips remote
// URLs, enabling strictly offline media ID derivation for legacy manifests.
func ExtractRawMediaSources(rawItemJSON []byte) map[string]string {
	if len(rawItemJSON) == 0 {
		return nil
	}
	var doc struct {
		Media []struct {
			Path   string `json:"path"`
			Source string `json:"source"`
		} `json:"media"`
	}
	if err := json.Unmarshal(rawItemJSON, &doc); err != nil || len(doc.Media) == 0 {
		return nil
	}
	var out map[string]string
	for _, m := range doc.Media {
		rel := strings.ToLower(cleanManifestRel(m.Path))
		src := strings.TrimSpace(m.Source)
		if rel == "" || src == "" {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(doc.Media))
		}
		if _, exists := out[rel]; !exists {
			out[rel] = src
		}
	}
	return out
}

// DeriveMediaIDFromSource offline-derives a sanitized platform media token from
// a legacy Media[].Source URL for Douyin, Weibo, or X (zero network requests).
// Returns "" when the URL is missing, belongs to an avatar/non-media/unsupported
// host, carries disallowed signature markers, or cannot be unambiguously mapped.
func DeriveMediaIDFromSource(site, rawSource string) string {
	normSite := strings.ToLower(strings.TrimSpace(site))
	raw := strings.TrimSpace(rawSource)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return ""
	}
	switch normSite {
	case "weibo":
		return deriveWeiboMediaIDFromURL(u, raw)
	case "x":
		return deriveXMediaIDFromURL(u)
	case "douyin":
		return deriveDouyinMediaIDFromURL(u)
	default:
		return ""
	}
}

func deriveWeiboMediaIDFromURL(u *url.URL, raw string) string {
	host := strings.ToLower(u.Hostname())
	if !hostMatchesSuffix(host, "sinaimg.cn") {
		return ""
	}
	// Skip avatar hosts (tva*/tvax*/eva*) and video/signed CDN hosts (*.us.sinaimg.cn).
	if strings.HasPrefix(host, "tva") || strings.HasPrefix(host, "eva") ||
		host == "us.sinaimg.cn" || strings.HasSuffix(host, ".us.sinaimg.cn") {
		return ""
	}
	// Reject query strings / signed parameters on Weibo image URLs.
	if strings.TrimSpace(u.RawQuery) != "" || hasSignedOrQueryMarkers(raw) {
		return ""
	}
	segs := splitCleanURLPath(u.Path)
	if len(segs) < 2 {
		return ""
	}
	for _, s := range segs {
		ls := strings.ToLower(s)
		if ls == "avatar" || ls == "face" || ls == "default" || strings.HasPrefix(ls, "image_default") {
			return ""
		}
	}
	last := segs[len(segs)-1]
	ext := strings.ToLower(path.Ext(last))
	if !isKnownImageExt(ext) {
		return ""
	}
	stem := strings.TrimSuffix(last, path.Ext(last))
	if !isValidDerivedMediaStem(stem, 4) {
		return ""
	}
	return SanitizeMediaToken(stem)
}

func deriveXMediaIDFromURL(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	if host != "pbs.twimg.com" && host != "video.twimg.com" && host != "video-s.twimg.com" {
		return ""
	}
	if xURLHasAuthOrSignedQuery(u) {
		return ""
	}
	segs := splitCleanURLPath(u.Path)
	if len(segs) < 2 {
		return ""
	}
	head := strings.ToLower(segs[0])
	switch head {
	case "media":
		if host != "pbs.twimg.com" || len(segs) != 2 {
			return ""
		}
		tok := cleanXMediaPathSegment(segs[1])
		if !isValidDerivedMediaStem(tok, 4) {
			return ""
		}
		return SanitizeMediaToken(XDerivedMediaIDPrefix + tok)

	case "tweet_video_thumb", "tweet_video":
		if len(segs) != 2 {
			return ""
		}
		tok := cleanXMediaPathSegment(segs[1])
		if !isValidDerivedMediaStem(tok, 4) {
			return ""
		}
		return SanitizeMediaToken(XDerivedMediaIDPrefix + tok)

	case "ext_tw_video_thumb", "ext_tw_video":
		id := strings.TrimSpace(segs[1])
		if !isAllDigits(id) || len(id) < 4 || len(id) > 32 {
			return ""
		}
		return SanitizeMediaToken("7_" + id)

	case "amplify_video_thumb", "amplify_video":
		id := strings.TrimSpace(segs[1])
		if !isAllDigits(id) || len(id) < 4 || len(id) > 32 {
			return ""
		}
		return SanitizeMediaToken("13_" + id)

	default:
		// Skip profile_images, profile_banners, card_img, ad_img, etc.
		return ""
	}
}

func deriveDouyinMediaIDFromURL(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	if !isDouyinMediaHost(host) {
		return ""
	}
	if strings.Contains(host, "avatar") {
		return ""
	}
	// 1. Explicit video_id / uri query parameters (e.g. /aweme/v1/play/?video_id=v0200...).
	q := u.Query()
	for _, key := range []string{"video_id", "uri"} {
		if rawVal := strings.TrimSpace(q.Get(key)); rawVal != "" {
			norm := normalizeDouyinDerivedURI(rawVal)
			if norm != "" {
				return norm
			}
		}
	}
	// 2. Image TOS object URI in path (e.g. /tos-cn-i-0813/<obj>~tplv-...jpeg).
	// Intentionally skip transcoded VOD stream buckets (tos-*-ve-*) on douyinvod.com
	// because each bitrate gear has a distinct transcode object ID that does NOT
	// match play_addr.uri.
	if hostMatchesSuffix(host, "douyinvod.com") {
		return ""
	}
	segs := splitCleanURLPath(u.Path)
	for _, s := range segs {
		ls := strings.ToLower(s)
		if strings.Contains(ls, "avatar") || ls == "aweme" || ls == "100x100" {
			return ""
		}
	}
	for i := 0; i+1 < len(segs); i++ {
		bucket := strings.TrimSpace(segs[i])
		lb := strings.ToLower(bucket)
		if !strings.HasPrefix(lb, "tos-") {
			continue
		}
		// Only derive Douyin image/note TOS buckets (e.g. tos-cn-i-0813, tos-alisg-i-...),
		// skipping video-transcode buckets (tos-*-ve-*, tos-*-v-*).
		if !strings.Contains(lb, "-i-") && !strings.Contains(lb, "-p-") {
			continue
		}
		obj := stripDouyinTemplateAndExt(segs[i+1])
		if !isValidDerivedMediaStem(obj, 6) {
			continue
		}
		return SanitizeMediaToken(bucket + "_" + obj)
	}
	return ""
}

func normalizeDouyinDerivedURI(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 140 || strings.Contains(s, "://") {
		return ""
	}
	s = stripDouyinTemplateAndExt(s)
	s = strings.Trim(s, "/")
	if s == "" {
		return ""
	}
	if strings.Contains(s, "/") {
		parts := strings.Split(s, "/")
		if len(parts) != 2 || !isValidDerivedMediaStem(parts[0], 3) || !isValidDerivedMediaStem(parts[1], 6) {
			return ""
		}
		s = parts[0] + "_" + parts[1]
	} else if !isValidDerivedMediaStem(s, 6) {
		return ""
	}
	return SanitizeMediaToken(s)
}

func stripDouyinTemplateAndExt(seg string) string {
	s := strings.TrimSpace(seg)
	if idx := strings.IndexByte(s, '~'); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, '@'); idx >= 0 {
		s = s[:idx]
	}
	ext := strings.ToLower(path.Ext(s))
	if isKnownImageExt(ext) || ext == ".mp4" || ext == ".mov" || ext == ".m4a" || ext == ".mp3" {
		s = strings.TrimSuffix(s, path.Ext(s))
	}
	return strings.TrimSpace(s)
}

func isDouyinMediaHost(host string) bool {
	for _, suf := range []string{
		"douyin.com",
		"iesdouyin.com",
		"douyinvod.com",
		"douyinpic.com",
		"douyincdn.com",
		"byteimg.com",
		"bytedance.com",
		"snssdk.com",
		"amemv.com",
		"zjcdn.com",
		"ibytedtos.com",
	} {
		if hostMatchesSuffix(host, suf) {
			return true
		}
	}
	return false
}

func hostMatchesSuffix(host, suffix string) bool {
	return host == suffix || strings.HasSuffix(host, "."+suffix)
}

func splitCleanURLPath(rawPath string) []string {
	var out []string
	for _, seg := range strings.Split(rawPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		out = append(out, seg)
	}
	return out
}

func isKnownImageExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp", ".heic", ".avif", ".bmp":
		return true
	default:
		return false
	}
}

func cleanXMediaPathSegment(seg string) string {
	s := strings.TrimSpace(seg)
	if colon := strings.LastIndexByte(s, ':'); colon > 0 {
		s = s[:colon]
	}
	ext := strings.ToLower(path.Ext(s))
	if isKnownImageExt(ext) || ext == ".mp4" {
		s = strings.TrimSuffix(s, path.Ext(s))
	}
	return strings.TrimSpace(s)
}

func xURLHasAuthOrSignedQuery(u *url.URL) bool {
	if u == nil || strings.TrimSpace(u.RawQuery) == "" {
		return false
	}
	for k := range u.Query() {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "format", "name", "tag":
			continue
		case "sig", "signature", "x-signature", "expires", "x-expires", "token", "auth", "policy", "key-pair-id", "cookie", "credential", "ssig", "kid":
			return true
		}
		if strings.Contains(lk, "sig") || strings.Contains(lk, "token") || strings.Contains(lk, "auth") || strings.Contains(lk, "expire") {
			return true
		}
	}
	return false
}

func isValidDerivedMediaStem(stem string, minLen int) bool {
	if len(stem) < minLen || len(stem) > 128 {
		return false
	}
	if genericMediaFilenameStems[strings.ToLower(stem)] {
		return false
	}
	if isAllDigits(stem) && len(stem) <= 4 {
		return false
	}
	for i := 0; i < len(stem); i++ {
		c := stem[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// DeriveMissingMediaIDs attempts strictly offline derivation and cross-syncing
// of missing MediaID / AssetIDs fields on meta using its in-memory Media[].Source,
// AssetIDs, NotePages, and DouyinVideo. Returns (changed, complete).
func DeriveMissingMediaIDs(meta *ItemMetadata) (changed bool, complete bool) {
	return DeriveMissingMediaIDsWithSources(meta, nil)
}

// DeriveMissingMediaIDsWithSources attempts strictly offline derivation and
// cross-syncing of missing MediaID / AssetIDs fields on meta using both
// rawSources (extracted from raw pre-sanitized item.json bytes, keyed by
// lowercase clean relative path) and in-memory meta.Media[].Source.
// Returns (changed, complete), where complete is !ItemHasMissingMediaIDs(*meta).
func DeriveMissingMediaIDsWithSources(meta *ItemMetadata, rawSources map[string]string) (changed bool, complete bool) {
	if meta == nil {
		return false, true
	}
	if !IsMediaIDProtectedSite(meta.Site) || meta.Kind == "live" || meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() {
		return false, true
	}

	site := strings.ToLower(strings.TrimSpace(meta.Site))
	srcByPath := make(map[string]string, len(rawSources)+len(meta.Media))
	for k, v := range rawSources {
		if rel := strings.ToLower(cleanManifestRel(k)); rel != "" && strings.TrimSpace(v) != "" {
			srcByPath[rel] = strings.TrimSpace(v)
		}
	}
	for _, mf := range meta.Media {
		if rel := strings.ToLower(cleanManifestRel(mf.Path)); rel != "" && strings.TrimSpace(mf.Source) != "" {
			if _, exists := srcByPath[rel]; !exists {
				srcByPath[rel] = strings.TrimSpace(mf.Source)
			}
		}
	}
	deriveFromRel := func(rel string) string {
		key := strings.ToLower(cleanManifestRel(rel))
		if key == "" {
			return ""
		}
		return DeriveMediaIDFromSource(site, srcByPath[key])
	}

	// 1. Single-video DouyinVideo cross-sync & derivation.
	if meta.DouyinVideo != nil && strings.TrimSpace(meta.DouyinVideo.File) != "" {
		cur := SanitizeMediaToken(meta.DouyinVideo.MediaID)
		if cur == "" && len(meta.NotePages) == 0 && len(meta.AssetIDs) == 1 {
			if tok := SanitizeMediaToken(meta.AssetIDs[0]); tok != "" {
				meta.DouyinVideo.MediaID = tok
				cur = tok
				changed = true
			}
		}
		if cur == "" {
			derived := deriveFromRel(meta.DouyinVideo.File)
			if derived == "" && site == "x" {
				// X video poster covers (ext_tw_video_thumb/<id>, amplify_video_thumb/<id>)
				// carry the exact authoritative numeric video ID ("7_<id>" / "13_<id>").
				// Never derive Weibo video ObjectID from a sinaimg.cn cover pic_id!
				for _, mf := range meta.Media {
					if mf.Role == "cover" && strings.TrimSpace(mf.Path) != "" {
						if covTok := deriveFromRel(mf.Path); strings.HasPrefix(covTok, "7_") || strings.HasPrefix(covTok, "13_") {
							derived = covTok
							break
						}
					}
				}
			}
			if derived == "" && site == "weibo" && len(meta.NotePages) == 0 {
				derived = weiboOwnVideoObjectID(*meta)
			}
			if derived != "" {
				meta.DouyinVideo.MediaID = derived
				changed = true
			}
		}
	}

	// 2. Multi-page NotePages cross-sync & derivation.
	if len(meta.NotePages) > 0 {
		for i := range meta.NotePages {
			pg := &meta.NotePages[i]
			cur := SanitizeMediaToken(pg.MediaID)
			if cur == "" && pg.VideoInfo != nil {
				if tok := SanitizeMediaToken(pg.VideoInfo.MediaID); tok != "" {
					pg.MediaID = tok
					cur = tok
					changed = true
				}
			}
			if cur == "" && len(meta.AssetIDs) == len(meta.NotePages) && i < len(meta.AssetIDs) {
				if tok := SanitizeMediaToken(meta.AssetIDs[i]); tok != "" {
					pg.MediaID = tok
					cur = tok
					changed = true
				}
			}
			if cur == "" {
				derived := deriveNotePageMediaIDOffline(site, *pg, deriveFromRel)
				if derived != "" {
					pg.MediaID = derived
					cur = derived
					changed = true
				}
			}
			if cur != "" && pg.VideoInfo != nil && SanitizeMediaToken(pg.VideoInfo.MediaID) == "" {
				pg.VideoInfo.MediaID = cur
				changed = true
			}
		}
	}

	// 3. Legacy manifests with primary Media[] files but neither NotePages nor DouyinVideo.
	if len(meta.NotePages) == 0 && (meta.DouyinVideo == nil || strings.TrimSpace(meta.DouyinVideo.File) == "") {
		var primary []MediaFile
		for _, mf := range meta.Media {
			if (mf.Role == "image" || mf.Role == "video" || mf.Role == "motion") && strings.TrimSpace(mf.Path) != "" {
				primary = append(primary, mf)
			}
		}
		if len(primary) > 0 && len(meta.AssetIDs) < len(primary) {
			derivedAssets := make([]string, 0, len(primary))
			allDerived := true
			for _, mf := range primary {
				if site == "weibo" && mf.Role == "video" {
					allDerived = false
					break
				}
				tok := deriveFromRel(mf.Path)
				if tok == "" {
					allDerived = false
					break
				}
				derivedAssets = append(derivedAssets, tok)
			}
			if allDerived && len(derivedAssets) == len(primary) {
				meta.AssetIDs = derivedAssets
				changed = true
			}
		}
	}

	// 4. Rebuild top-level AssetIDs when missing and all active slots now have IDs.
	// Skip when meta.Article != nil because X Articles also include article block
	// media IDs in AssetIDs beyond NotePages.
	if len(meta.AssetIDs) == 0 && meta.Article == nil {
		if len(meta.NotePages) > 0 {
			allPagesHaveID := true
			assets := make([]string, 0, len(meta.NotePages))
			for i := range meta.NotePages {
				tok := SanitizeMediaToken(meta.NotePages[i].MediaID)
				if tok == "" {
					allPagesHaveID = false
					break
				}
				assets = append(assets, tok)
			}
			if allPagesHaveID && len(assets) > 0 {
				meta.AssetIDs = assets
				changed = true
			}
		} else if meta.DouyinVideo != nil {
			if tok := SanitizeMediaToken(meta.DouyinVideo.MediaID); tok != "" {
				meta.AssetIDs = []string{tok}
				changed = true
			}
		}
	}

	complete = !ItemHasMissingMediaIDs(*meta)
	if complete && meta.NeedsMediaIDBackfill {
		meta.NeedsMediaIDBackfill = false
		changed = true
	}
	return changed, complete
}

// weiboOwnVideoObjectID returns the ObjectID of the video card on the post that
// carries a legacy single video: the origin post when the video came from it,
// the post itself when it has no origin. Links were saved together with the
// cached file, so that card names the cached video. A repost whose video is its own has
// no link that reliably names that video, so nothing is derived. Every
// recognised video page link counts; two different videos, or a video page
// link whose ID cannot be read, make the result ambiguous and yield "".
func weiboOwnVideoObjectID(meta ItemMetadata) string {
	links := meta.Links
	if meta.Origin != nil {
		if !weiboVideoFromOrigin(meta) {
			return ""
		}
		links = meta.Origin.Links
	}
	found := ""
	for _, l := range links {
		oid, isVideoPage := weiboVideoPageObjectID(l.URL)
		if !isVideoPage {
			continue
		}
		if oid == "" || (found != "" && found != oid) {
			return ""
		}
		found = oid
	}
	return SanitizeMediaToken(found)
}

func weiboVideoFromOrigin(meta ItemMetadata) bool {
	if meta.Origin != nil && meta.Origin.VideoFromOrigin {
		return true
	}
	for _, m := range meta.Media {
		if m.Role == "video" && m.FromOrigin {
			return true
		}
	}
	return false
}

var reWeiboVideoObjectID = regexp.MustCompile(`^1034:[A-Za-z0-9_-]{6,64}$`)

// weiboVideoPageObjectID recognises the Weibo video page link forms the
// resolver accepts and returns the ObjectID they name ("" when unreadable).
func weiboVideoPageObjectID(raw string) (oid string, isVideoPage bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	q := u.Query()
	var candidate string
	switch {
	case host == "weibo.com" && len(segs) >= 3 && strings.EqualFold(segs[0], "tv") && strings.EqualFold(segs[1], "show"):
		candidate = segs[2]
	case host == "video.weibo.com" && len(segs) >= 1 && strings.EqualFold(segs[0], "show"):
		candidate = q.Get("fid")
	case host == "m.weibo.cn" && len(segs) >= 3 && strings.EqualFold(segs[0], "s") && strings.EqualFold(segs[1], "video") && (strings.EqualFold(segs[2], "index") || strings.EqualFold(segs[2], "show")):
		candidate = q.Get("object_id")
		if candidate == "" {
			candidate = q.Get("fid")
		}
	default:
		return "", false
	}
	if decoded, err := url.PathUnescape(candidate); err == nil {
		candidate = decoded
	}
	candidate = strings.TrimSpace(candidate)
	if !reWeiboVideoObjectID.MatchString(candidate) {
		return "", true
	}
	return candidate, true
}

func deriveNotePageMediaIDOffline(site string, pg NotePageRecord, deriveFromRel func(string) string) string {
	kind := strings.ToLower(strings.TrimSpace(pg.Kind))
	switch site {
	case "weibo":
		// Weibo video pages use ObjectID ("1034:<id>"), NEVER cover sinaimg pic_id.
		if kind == "video" && !pg.GIF {
			return ""
		}
		if tok := deriveFromRel(pg.Image); tok != "" {
			return tok
		}
		return deriveFromRel(pg.NoWatermark)

	case "x":
		if pg.GIF || kind == "gif" || kind == "animated_gif" {
			if tok := deriveFromRel(pg.Video); tok != "" {
				return tok
			}
			if tok := deriveFromRel(pg.Cover); tok != "" {
				return tok
			}
			return deriveFromRel(pg.Image)
		}
		if kind == "video" {
			if tok := deriveFromRel(pg.Video); tok != "" {
				return tok
			}
			if covTok := deriveFromRel(pg.Cover); strings.HasPrefix(covTok, "7_") || strings.HasPrefix(covTok, "13_") {
				return covTok
			}
			return ""
		}
		return deriveFromRel(pg.Image)

	case "douyin":
		// Douyin mixed-note video pages use the video stream URI ("v0200..."),
		// NEVER the cover image TOS object ID ("tos-cn-i-*"), because remote
		// douyinPageMediaID resolves a pure video URI without a cover half.
		if kind == "video" {
			return deriveFromRel(pg.Video)
		}
		imgTok := deriveFromRel(pg.Image)
		vidTok := ""
		if pg.Motion != "" {
			vidTok = deriveFromRel(pg.Motion)
		}
		if vidTok == "" && pg.Video != "" {
			vidTok = deriveFromRel(pg.Video)
		}
		if imgTok != "" && vidTok != "" && imgTok != vidTok {
			return SanitizeMediaToken(imgTok + ":" + vidTok)
		}
		if vidTok != "" {
			return vidTok
		}
		return imgTok

	default:
		return ""
	}
}

// DeriveMissingMediaIDsFromDiskIfMissing runs DeriveMissingMediaIDs on meta and,
// if media IDs are still missing and meta.ItemDir is set, reads raw item.json
// from disk (before SanitizeItemMetadata strips legacy Media[].Source) to derive
// clean tokens offline with zero network requests.
func DeriveMissingMediaIDsFromDiskIfMissing(meta *ItemMetadata) (changed bool, complete bool) {
	if meta == nil {
		return false, true
	}
	changed, complete = DeriveMissingMediaIDs(meta)
	if complete || strings.TrimSpace(meta.ItemDir) == "" || !IsMediaIDProtectedSite(meta.Site) {
		return changed, complete
	}
	itemJSONPath, err := ResolveItemPathRead(meta.ItemDir, DefaultManifestFileName)
	if err != nil {
		return changed, complete
	}
	info, err := os.Stat(itemJSONPath)
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > maxRawItemJSONBytesForDerive {
		if altPath, altErr := ResolveItemPathRead(meta.ItemDir, WatchLaterManifestName); altErr == nil {
			if altInfo, sErr := os.Stat(altPath); sErr == nil && !altInfo.IsDir() && altInfo.Size() > 0 && altInfo.Size() <= maxRawItemJSONBytesForDerive {
				itemJSONPath = altPath
				info = altInfo
				err = nil
			}
		}
	}
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > maxRawItemJSONBytesForDerive {
		return changed, complete
	}
	raw, err := os.ReadFile(itemJSONPath)
	if err != nil {
		return changed, complete
	}
	rawSources := ExtractRawMediaSources(raw)
	if len(rawSources) == 0 {
		return changed, complete
	}
	c2, comp2 := DeriveMissingMediaIDsWithSources(meta, rawSources)
	return changed || c2, comp2
}

// MediaIDsMatch reports whether localID and remoteID (supplemented by remoteURLs
// for offline URL-derived X tokens or empty remote IDs) identify the same
// underlying media asset on site.
func MediaIDsMatch(site, localID, remoteID string, remoteURLs ...string) bool {
	l := SanitizeMediaToken(localID)
	r := SanitizeMediaToken(remoteID)
	if l == "" {
		return false
	}
	if r != "" && l == r {
		return true
	}
	normSite := strings.ToLower(strings.TrimSpace(site))
	switch normSite {
	case "x":
		if strings.HasPrefix(l, XDerivedMediaIDPrefix) || r == "" {
			for _, u := range remoteURLs {
				if derived := DeriveMediaIDFromSource("x", u); derived != "" && derived == l {
					return true
				}
			}
		}
		// Match ext_tw_video ("7_<id>") / amplify_video ("13_<id>") against remote URLs
		// if remoteID was omitted or differs only by prefix.
		if r == "" && (strings.HasPrefix(l, "7_") || strings.HasPrefix(l, "13_")) {
			for _, u := range remoteURLs {
				if derived := DeriveMediaIDFromSource("x", u); derived != "" && derived == l {
					return true
				}
			}
		}
		return false

	case "douyin":
		if r != "" {
			// Handle Douyin LivePhoto/video composite ID ("<imgURI>:<vidURI>") when
			// offline derivation recovered only one half from legacy Media[].Source.
			if !strings.Contains(l, ":") && strings.Contains(r, ":") {
				rImg, rVid, _ := strings.Cut(r, ":")
				if l == rImg || l == rVid {
					return true
				}
			} else if strings.Contains(l, ":") && !strings.Contains(r, ":") {
				lImg, lVid, _ := strings.Cut(l, ":")
				if r == lImg || r == lVid {
					return true
				}
			}
			return false
		}
		for _, u := range remoteURLs {
			if derived := DeriveMediaIDFromSource("douyin", u); derived != "" && derived == l {
				return true
			}
		}
		return false

	case "weibo":
		if r == "" {
			for _, u := range remoteURLs {
				if derived := DeriveMediaIDFromSource("weibo", u); derived != "" && derived == l {
					return true
				}
			}
		}
		return false

	default:
		return false
	}
}

func xMediaTokensComparable(localTok, derivedTok string) bool {
	if strings.HasPrefix(localTok, XDerivedMediaIDPrefix) && strings.HasPrefix(derivedTok, XDerivedMediaIDPrefix) {
		return true
	}
	isNumericVideoKey := func(tok string) bool {
		return strings.HasPrefix(tok, "7_") || strings.HasPrefix(tok, "13_")
	}
	return isNumericVideoKey(localTok) && isNumericVideoKey(derivedTok)
}

// MediaIDsConflict reports whether localID and remoteID (plus remoteURLs)
// affirmatively disagree (indicating a swapped or reordered media asset).
// Returns false when localID is empty (missing local IDs are guarded separately).
func MediaIDsConflict(site, localID, remoteID string, remoteURLs ...string) bool {
	l := SanitizeMediaToken(localID)
	if l == "" {
		return false
	}
	r := SanitizeMediaToken(remoteID)
	if r == "" {
		normSite := strings.ToLower(strings.TrimSpace(site))
		hasRemoteToken := false
		for _, u := range remoteURLs {
			if derived := DeriveMediaIDFromSource(normSite, u); derived != "" {
				// On X, only compare derived URL tokens within the same namespace
				// (xmedia: vs xmedia:, or numeric 7_/13_ vs 7_/13_) so a local
				// GraphQL photo/GIF key (3_/16_) never false-conflicts against
				// xmedia: when remote omits MediaKey.
				if normSite == "x" && !xMediaTokensComparable(l, derived) {
					continue
				}
				hasRemoteToken = true
				if MediaIDsMatch(normSite, l, derived, remoteURLs...) {
					return false
				}
			}
		}
		return hasRemoteToken
	}
	return !MediaIDsMatch(site, l, r, remoteURLs...)
}
