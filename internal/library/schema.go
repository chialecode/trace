package library

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// CurrentSchemaVersion is the SQLite PRAGMA user_version written to library.db.
const CurrentSchemaVersion = 2

// CurrentCacheStandardVersion identifies the legacy cross-site cache completeness
// baseline (v2). New code should use SiteCacheStandardVersion(site, kind) so each
// site/kind can advance its backfill baseline independently (DEC-096).
const CurrentCacheStandardVersion = 2

// Per-site cache standard baseline versions recorded on item.json manifests
// without bumping item.json (v1), library.db (v2), or cache-queue.json (v3) (DEC-096).
const (
	// BilibiliVideoStandardVersion = 5 builds on v3 (chapters/view_points,
	// full P1..PN extras/AI-subtitle tracking, RemotePartCount) and adds
	// @-stripped/magic-sniffed cover upgrades, unified video quality caps,
	// and defragmented verified Hi-Res/Dolby audio sidecar .m4a files.
	BilibiliVideoStandardVersion = 5
	// BilibiliDynamicStandardVersion = 5 builds on v3 (forward orig.json,
	// path-aligned live motion photos, linked video checks, AssetIDs, legacy
	// inline link cleanup) and adds @-stripped/magic-sniffed dynamic image
	// upgrades, rich_text_nodes[].pics, MAJOR_TYPE_UGC_SEASON, and card covers.
	BilibiliDynamicStandardVersion = 5
	// DouyinCacheStandardVersion = 7 covers v3 (OriginalState anti-loop tracking,
	// same-resolution higher-bitrate & mixed-note video upgrades, cover backfill,
	// and AssetIDs/MediaID completion), v4 (.jpeg/.png & ImageX template image/cover
	// upgrades over .webp/.heic, pixel-first resolution tier & Tier>HDR>FPS>Codec
	// video selection, OriginalURLs regression guard / >=2160 cap / note-video &
	// LivePhoto OriginalURLs, LivePhoto VideoInfo & ISO MP4 repackage, and
	// music.extra BGM recovery), v5 (advisory-dims Live Photo .webp/.heic ->
	// .jpg upgrades verified by decoded on-disk pixels, true decoded image
	// dimensions persisted on MediaFile/NotePageRecord, and resolution-first
	// ImageX URL ranking), and v6 (removing blind "original" resolution bypasses
	// & downgrade misclassifications so historical lower-resolution "original"
	// videos upgrade to higher-resolution bit_rate[] streams while preserving
	// equal-or-higher-resolution genuine originals, plus 64 KiB Range pre-probe
	// before full OriginalURLs download).
	DouyinCacheStandardVersion = 7
	// WeiboNoWMStandardVersion = 3 is the historical baseline that introduced
	// dual-save watermark-free (/oslarge/) companion images (DEC-078/DEC-079).
	WeiboNoWMStandardVersion = 3
	// WeiboNoWMStatePending and WeiboNoWMStateChecked decouple Weibo /oslarge/
	// companion evaluation from CacheStandardVersion (item.json stays v1).
	WeiboNoWMStatePending = "pending"
	WeiboNoWMStateChecked = "checked"
	// WeiboCacheStandardVersion = 8 covers v3 (/oslarge/ companions + legacy link
	// cleanup), v4 (DEC-094 editHistory backfill, EditCount sync, structured
	// Links/Origin.Links, uniform stamping), v5 (top-stream-only video mirror
	// contract, HDR/FPS/bitrate/component video selection, full-res static/card
	// cover promotion, InlinePicURL & outer mix_media_info LivePhoto extraction,
	// GIF:true metadata & GIFVideoURL MP4 fallback), and v6 (portrait 360x480
	// placeholder GIF detection & repair guard, on-disk decoded image/cover dims,
	// video cover quality backfill, LegacyFallback /tv/api/component probing,
	// probed MP4 FPS/bitrate/codec & HDR/DynamicRange persistence with anti-loop
	// checked ceilings).
	WeiboCacheStandardVersion = 8
	// XCacheStandardVersion = 6 builds on v3 (DEC-093 CardKindArticle -> ItemArticle,
	// DEC-091 metadata backfill, note_tweet expansion, SelfThreadID threads) and v4
	// (Issue #215 mirror-safe top-variant MP4s, bitrate-less resolution sort, real
	// video codec parsing, video-s.twimg.com host support, _original card covers,
	// RT/Quote X Articles, RT-of-Quote / thread-quoted / unified_card /
	// note_tweet.media.inline_media / Article extra & video/GIF media, non-/media/
	// thumbnail preservation) by adding Issue #241 disk-dimension image/cover/article
	// upgrade checks with X-specific upgrade options, decoded image/cover dimensions
	// (without video-dim pollution on covers), post-download video pixel non-downgrade
	// guards (preserving X nominal bitrate semantics), mixed-post nil VideoInfo &
	// zero-bitrate video upgrade parity, and dimensionless-variant sort hardening.
	XCacheStandardVersion = 6
)

// SiteCacheStandardVersion returns the active cache completeness and metadata
// enrichment baseline for a given (site, kind) pair (DEC-096).
func SiteCacheStandardVersion(site, kind string) int {
	normSite := strings.ToLower(strings.TrimSpace(site))
	normKind := strings.ToLower(strings.TrimSpace(kind))
	if normSite == "" {
		normSite = "bilibili"
	}
	switch normSite {
	case "bilibili":
		switch normKind {
		case "video":
			return BilibiliVideoStandardVersion
		case "dynamic":
			return BilibiliDynamicStandardVersion
		default:
			return CurrentCacheStandardVersion
		}
	case "douyin":
		switch normKind {
		case "video", "dynamic", "note":
			return DouyinCacheStandardVersion
		default:
			return CurrentCacheStandardVersion
		}
	case "weibo":
		switch normKind {
		case "video", "dynamic":
			return WeiboCacheStandardVersion
		default:
			return CurrentCacheStandardVersion
		}
	case "x":
		switch normKind {
		case "dynamic", "video":
			return XCacheStandardVersion
		default:
			return CurrentCacheStandardVersion
		}
	default:
		return CurrentCacheStandardVersion
	}
}

// ItemMetadata is the canonical on-disk schema for item.json (INV-02).
// It is backward-compatible with earlier TRACE item.json files in trace-data/library/.
type ItemMetadata struct {
	// GridFile identifies one media file in a file-size ordered query.
	GridFile        string             `json:"-"`
	Version         int                `json:"version"`
	ID              string             `json:"id"`
	Site            string             `json:"site"`
	Kind            string             `json:"kind"`   // "video", "dynamic", "live"
	Status          string             `json:"status"` // "complete", "partial", "missing_files", "recording", "failed"
	Title           string             `json:"title"`
	Desc            string             `json:"desc,omitempty"`
	Text            string             `json:"text,omitempty"`
	DynamicType     string             `json:"dynamicType,omitempty"`
	TypeLabel       string             `json:"typeLabel,omitempty"`
	URL             string             `json:"url"`
	PubTs           int64              `json:"pubTs"`
	CachedAt        string             `json:"cachedAt"`
	Duration        int                `json:"duration,omitempty"`
	Author          ItemAuthor         `json:"author"`
	Media           []MediaFile        `json:"media,omitempty"`
	Parts           []VideoPartRecord  `json:"parts,omitempty"`
	DouyinVideo     *DouyinVideoInfo   `json:"douyinVideo,omitempty"`
	NotePages       []NotePageRecord   `json:"notePages,omitempty"`
	Music           *MusicInfo         `json:"music,omitempty"`
	ExpectedPages   []int              `json:"expectedPages,omitempty"`
	RemotePartCount int                `json:"remotePartCount,omitempty"`
	PendingParts    []string           `json:"pendingParts,omitempty"`
	Live            *LiveRecordingInfo `json:"live,omitempty"`
	Videos          []string           `json:"videos,omitempty"`
	Missing         []MissingRecord    `json:"missing,omitempty"`
	// IgnoredMissing records previously missing attachments explicitly accepted
	// by the user when keeping a partial local cache (item.json stays v1).
	// Completeness checks (NeedsCompletion / ComputeDotState) inspect only
	// active Missing, never IgnoredMissing.
	IgnoredMissing []MissingRecord `json:"ignoredMissing,omitempty"`
	// SkipAutoRecheck suppresses automatic full-cache sweeps, historical
	// backfill scans, and background upgrade checks for this item while still
	// allowing explicit manual recache/upgrade actions (item.json stays v1).
	SkipAutoRecheck bool `json:"skipAutoRecheck,omitempty"`
	// SkipAutoRecheckVersion records the SiteCacheStandardVersion active when
	// SkipAutoRecheck was set (0 for legacy manifests). Automatic recheck stays
	// paused while SkipAutoRecheck && SkipAutoRecheckVersion >= targetStd; when
	// a site's standard version bumps above SkipAutoRecheckVersion, the item is
	// automatically released for one standard-upgrade recheck (item.json stays v1).
	SkipAutoRecheckVersion int    `json:"skipAutoRecheckVersion,omitempty"`
	DirectCached           bool   `json:"directCached,omitempty"`
	UpgradeCheckedAt       string `json:"upgradeCheckedAt,omitempty"`
	UpgradeAvailable       bool   `json:"upgradeAvailable,omitempty"`
	UpgradeHint            string `json:"upgradeHint,omitempty"`
	// Via is set when the item is stored under another creator's folder
	// than its author's (a forwarded post's content, or a collaboration video
	// cached for a member who is not the uploader; DEC-056). Optional; older
	// manifests have none.
	Via *ItemVia `json:"via,omitempty"`
	// Origin records the retweeted/forwarded original post metadata directly
	// inside item.json (optional; older manifests have none, schema version unchanged).
	Origin *ItemOrigin `json:"origin,omitempty"`
	// InReplyTo records the parent post this item replies to (DEC-091).
	// Optional; older manifests have none and item.json stays version 1.
	InReplyTo *ItemReplyTarget `json:"inReplyTo,omitempty"`
	// Card records a degraded non-media rich card attached to the post
	// (e.g. Weibo article, vote, music, webpage, or live card; no signed URLs).
	Card *ItemRichCard `json:"card,omitempty"`
	// Article records structured long-form article content and local relative
	// media paths (e.g. X Articles, DEC-093). Optional; item.json stays version 1.
	Article *ItemArticle `json:"article,omitempty"`
	// Thread records author self-reply thread segments cached together into the
	// same item (e.g. X author self-reply threads). Optional; older manifests have none.
	Thread []ItemThreadPart `json:"thread,omitempty"`
	// Links records human-readable hyperlink labels and safe HTTP(S) destination
	// URLs extracted from the post body (DEC-073). Optional; older manifests have none.
	Links []ItemLink `json:"links,omitempty"`
	// CachedBy is the TRACE installation that cached the item (DEC-062 ⑧);
	// optional, older manifests have none.
	CachedBy *ItemNode `json:"cachedBy,omitempty"`
	// CacheStandardVersion records the cache capability baseline under which
	// this item was cached or verified; 0 means an older manifest.
	CacheStandardVersion int `json:"cacheStandardVersion,omitempty"`
	// WeiboNoWMState tracks Weibo watermark-free (/oslarge/) companion
	// evaluation independently of CacheStandardVersion ("", "pending",
	// "checked"; item.json stays v1, library.db stays v2).
	WeiboNoWMState string `json:"weiboNoWMState,omitempty"`
	// RecheckedAt is the RFC3339 timestamp of the last full-cache / deep
	// update inspection for this item.
	RecheckedAt string `json:"recheckedAt,omitempty"`
	// RecheckedStandardVersion records the SiteCacheStandardVersion active when
	// RecheckedAt was stamped on a deleted/forbidden/downgraded probe so Gate C
	// cooldown applies to already-probed items at the current standard without
	// hiding older-standard items from a new standard's backfill (item.json stays v1).
	RecheckedStandardVersion int `json:"recheckedStandardVersion,omitempty"`
	// QualityRecheckedAt is the RFC3339 timestamp when this item completed its
	// one-time delayed quality recheck (or was inspected by full_cache after
	// the delayed window), preventing repeat delayed rechecks (#297; item.json stays v1).
	QualityRecheckedAt string `json:"qualityRecheckedAt,omitempty"`
	// EditTs and EditCount record sanitized source edit metadata for detecting
	// substantive post/work revisions across full-cache sweeps.
	EditTs    int64 `json:"editTs,omitempty"`
	EditCount int   `json:"editCount,omitempty"`
	// EditHistory stores sanitized historical revisions of an edited post
	// (e.g. Weibo /ajax/statuses/editHistory, DEC-094). Optional; item.json stays version 1.
	EditHistory []ItemEditRevision `json:"editHistory,omitempty"`
	// TextHistory monotonically retains replaced titles and descriptions
	// (e.g. Bilibili video title/description changes, #294). Capped at
	// MaxTextHistoryRevisions; optional, item.json stays version 1.
	TextHistory []ItemTextRevision `json:"textHistory,omitempty"`
	// AssetIDs stores sanitized platform media identifiers (never URLs, query
	// strings, paths, or credentials) in order for V1-vs-V2 diffing.
	AssetIDs []string `json:"assetIds,omitempty"`
	// NeedsMediaIDBackfill marks a Douyin/Weibo/X item whose existing cached
	// media still lack verified media IDs (even after offline Source derivation)
	// so automatic paths only add missing slots and never replace existing valid
	// local media until IDs are backfilled (#295; item.json stays version 1).
	NeedsMediaIDBackfill bool `json:"needsMediaIdBackfill,omitempty"`
	// ArchivedOf is the canonical item key ("<site>:<kind>:<raw_id>") of the
	// live item when this entry is an independent archived V1 snapshot created
	// by "保留两版" (keep_both).
	ArchivedOf string `json:"archivedOf,omitempty"`
	// RepairRecords records sanitized offline self-heal actions applied to this
	// item (capped at MaxRepairRecords; item.json stays version 1).
	RepairRecords []ItemRepairRecord `json:"repairRecords,omitempty"`

	// Runtime-populated fields
	ItemKey    string `json:"itemKey,omitempty"`
	RawID      string `json:"rawId,omitempty"`
	ItemDir    string `json:"itemDir,omitempty"`
	TotalBytes int64  `json:"totalBytes,omitempty"`
}

const (
	LiveIncidentReconnect     = "reconnect"
	LiveIncidentLostSegments  = "lost_segments"
	LiveIncidentSlow          = "slow"
	LiveIncidentDisk          = "disk"
	LiveIncidentConvertFailed = "convert_failed"

	MaxLiveIncidentsPerSession = 200
)

// LiveIncident records an anomaly observed during a live recording session (DEC-051 ③).
// It never stores stream URLs, query parameters, or credentials.
type LiveIncident struct {
	Kind         string  `json:"kind"`                   // "reconnect", "lost_segments", "slow", "disk", "convert_failed"
	At           string  `json:"at"`                     // RFC3339 timestamp when the incident occurred or started
	EndedAt      string  `json:"endedAt,omitempty"`      // RFC3339 timestamp of closure or latest coalesced event
	DurationSec  float64 `json:"durationSec,omitempty"`  // Affected duration in seconds (reconnect wait, lost gap, or slow span)
	LostSegments int     `json:"lostSegments,omitempty"` // Dropped HLS media segment count (>0 for HLS sequence jumps)
	Count        int     `json:"count,omitempty"`        // Number of coalesced occurrences (>=1)
	Part         string  `json:"part,omitempty"`         // Local part file basename (never a URL or directory path)
	Reason       string  `json:"reason,omitempty"`       // Sanitized human-readable reason
}

type LiveRecordingInfo struct {
	RoomID          int64             `json:"roomId"`
	RoomIDStr       string            `json:"roomIdStr,omitempty"`
	WebRID          string            `json:"webRid,omitempty"`
	LiveSince       int64             `json:"liveSince"`
	StartedAt       string            `json:"recordStartedAt"`
	EndedAt         string            `json:"recordEndedAt,omitempty"`
	EndTitle        string            `json:"endTitle,omitempty"`
	StopReason      string            `json:"stopReason,omitempty"`
	Source          string            `json:"source"`
	LastSequence    int64             `json:"lastSequence"`
	HasSequence     bool              `json:"hasSequence"`
	LastSequenceAt  string            `json:"lastSequenceAt,omitempty"`
	PendingFile     string            `json:"pendingFile,omitempty"`
	PendingBytes    int64             `json:"pendingBytes,omitempty"`
	PendingDuration float64           `json:"pendingDuration,omitempty"`
	Codec           string            `json:"codec,omitempty"`
	Quality         int               `json:"quality,omitempty"`
	QualityName     string            `json:"qualityName,omitempty"`
	Segments        []LiveSegmentInfo `json:"segments,omitempty"`
	Incidents       []LiveIncident    `json:"incidents,omitempty"`
	// AudioOnlyPending lists the pending part names ("part-NNN.mp4.part") that
	// were recorded from an audio-only stream (DEC-113), so finalize and crash
	// recovery accept them without a video track. Optional; absent in older
	// manifests, where every part is a video part.
	AudioOnlyPending []string `json:"audioOnlyPending,omitempty"`
}

type LiveSegmentInfo struct {
	File        string  `json:"file"`
	Bytes       int64   `json:"bytes"`
	SHA256      string  `json:"sha256"`
	DurationSec float64 `json:"durationSec"`
	Codec       string  `json:"codec"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	Quality     int     `json:"quality"`
	QualityName string  `json:"qualityName,omitempty"`
	// AudioOnly marks an audio-only segment (no video track, DEC-113). Optional.
	AudioOnly bool `json:"audioOnly,omitempty"`
}

// MissingRecord describes a missing media component and the reason.
type MissingRecord struct {
	Item   string `json:"item"`
	Reason string `json:"reason"`
}

// MaxRepairRecords bounds ItemMetadata.RepairRecords persisted inside item.json.
const MaxRepairRecords = 50

// SwapLostMissingReason is the canonical MissingRecord.Reason written when
// offline self-heal detects a manifest-registered file lost during a swap race.
const SwapLostMissingReason = "本地文件在替换中丢失"

// ItemRepairRecord records a sanitized offline self-heal action applied to an
// item (e.g. restoring a backed-up file, quarantining a leftover swap file,
// adopting valid on-disk media metadata, or recording a missing file). It never
// stores remote URLs, credentials, or local absolute paths; item.json stays v1.
type ItemRepairRecord struct {
	At     string `json:"at"`
	Action string `json:"action"`
	Path   string `json:"path,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// AuthorRef identifies a creator by (site, uid) across Bilibili (decimal mid) and Douyin (sec_uid).
type AuthorRef struct {
	Site string `json:"site"`
	UID  string `json:"uid"`
}

type ItemAuthor struct {
	Site        string `json:"site,omitempty"`
	UID         string `json:"uid,omitempty"`
	UniqueID    string `json:"uniqueId,omitempty"`
	Mid         int64  `json:"mid"`
	Name        string `json:"name"`
	Face        string `json:"face"`
	LatestPubTs int64  `json:"latestPubTs,omitempty"`
	ItemCount   int    `json:"itemCount,omitempty"`
	TotalBytes  int64  `json:"totalBytes,omitempty"`
}

// Reasons recorded in ItemVia.
const (
	ViaForward = "forward"
	ViaCollab  = "collab"
)

// ItemNode names a TRACE installation: its random node ID and a readable
// name (the computer's or the remote's name).
type ItemNode struct {
	Node string `json:"node"`
	Name string `json:"name,omitempty"`
}

// ItemVia records the creator an item was cached for when that creator is not
// the item's author (DEC-056). It never changes Author.
type ItemVia struct {
	Reason    string `json:"reason"` // ViaForward or ViaCollab
	Site      string `json:"site,omitempty"`
	UID       string `json:"uid"`
	Name      string `json:"name,omitempty"`
	DynamicID string `json:"dynamicId,omitempty"` // forwarding post, for ViaForward
}

// ItemRichCard records sanitized metadata for a degraded non-media card attached to a post.
type ItemRichCard struct {
	Kind  string `json:"kind,omitempty"` // "article", "vote", "music", "webpage", "live"
	Label string `json:"label,omitempty"`
	Title string `json:"title,omitempty"`
	Desc  string `json:"desc,omitempty"`
	URL   string `json:"url,omitempty"`
}

// ItemArticleBlock records one ordered rich-text, inline-image, or embedded-tweet
// block of a cached long-form article (e.g. X Articles, DEC-093).
// It never stores remote CDN URLs, query parameters, or absolute local paths.
type ItemArticleBlock struct {
	Type     string     `json:"type"`
	Text     string     `json:"text,omitempty"`
	Links    []ItemLink `json:"links,omitempty"`
	MediaRel string     `json:"mediaRel,omitempty"`
	TweetID  string     `json:"tweetId,omitempty"`
}

// ItemArticle stores structured long-form article content persisted inside
// item.json (schema version remains 1, DEC-093). CoverRel and Block.MediaRel
// hold only local item-relative paths registered in ItemMetadata.Media.
type ItemArticle struct {
	Title     string             `json:"title,omitempty"`
	CoverRel  string             `json:"coverRel,omitempty"`
	PlainText string             `json:"plainText,omitempty"`
	Blocks    []ItemArticleBlock `json:"blocks,omitempty"`
}

// ItemLink records one human-readable hyperlink label paired with its safe
// external HTTP(S) target URL inside item.json (DEC-073).
type ItemLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// ItemEditRevision records one cached historical revision of an edited post
// persisted inside item.json (schema version remains 1, DEC-094). MediaPaths
// stores only local item-relative paths registered in ItemMetadata.Media (never
// remote CDN URLs, query parameters, signatures, or credentials).
type ItemEditRevision struct {
	Version    int        `json:"version"`
	EditTs     int64      `json:"editTs,omitempty"`
	Text       string     `json:"text,omitempty"`
	Links      []ItemLink `json:"links,omitempty"`
	MediaPaths []string   `json:"mediaPaths,omitempty"`
}

// ItemReplyTarget records sanitized identifiers of the parent post being replied to (DEC-091).
// It never stores URLs, query parameters, signatures, or credentials.
type ItemReplyTarget struct {
	StatusID   string `json:"statusId,omitempty"`
	UserID     string `json:"userId,omitempty"`
	ScreenName string `json:"screenName,omitempty"`
}

// ItemThreadPart records one author self-reply segment persisted inside the same
// cached item (e.g. X author self-reply threads). Optional; library.db stays v2.
type ItemThreadPart struct {
	ID           string      `json:"id,omitempty"`
	PubTs        int64       `json:"pubTs,omitempty"`
	Text         string      `json:"text,omitempty"`
	Links        []ItemLink  `json:"links,omitempty"`
	MediaIndexes []int       `json:"mediaIndexes,omitempty"`
	Origin       *ItemOrigin `json:"origin,omitempty"`
}

// ItemOrigin records the retweeted/forwarded original post snapshot inside item.json.
// All origin media files live inside the forwarder's forwards/ item folder and are tagged
// via NotePageRecord.FromOrigin / NotePageRecord.FromNestedOrigin /
// MediaFile.FromOrigin / MediaFile.FromNestedOrigin / ItemOrigin.VideoFromOrigin.
// Origin allows at most 1 nested level (strictly capped by SanitizeItemMetadata / MergeItemMetadata).
type ItemOrigin struct {
	Site              string           `json:"site,omitempty"`
	ID                string           `json:"id,omitempty"`
	MblogID           string           `json:"mblogid,omitempty"`
	CanonicalURL      string           `json:"canonicalUrl,omitempty"`
	Author            ItemAuthor       `json:"author,omitempty"`
	PubTs             int64            `json:"pubTs,omitempty"`
	Title             string           `json:"title,omitempty"`
	Text              string           `json:"text,omitempty"`
	Links             []ItemLink       `json:"links,omitempty"`
	Card              *ItemRichCard    `json:"card,omitempty"`
	InReplyTo         *ItemReplyTarget `json:"inReplyTo,omitempty"`
	Origin            *ItemOrigin      `json:"origin,omitempty"`
	Unavailable       bool             `json:"unavailable,omitempty"`
	UnavailableReason string           `json:"unavailableReason,omitempty"`
	VideoFromOrigin   bool             `json:"videoFromOrigin,omitempty"`
}

// IsForwardContent reports whether the item is a forwarded post or content
// cached because of one (media library "转发" filter, DEC-056).
func (m ItemMetadata) IsForwardContent() bool {
	if m.Via != nil && m.Via.Reason == ViaForward {
		return true
	}
	dt := strings.TrimSpace(m.DynamicType)
	return m.Kind == "dynamic" && (strings.EqualFold(dt, "DYNAMIC_TYPE_FORWARD") || strings.EqualFold(dt, "forward"))
}

// IsArchivedSnapshot reports whether the item is an independent archived prior
// version ("保留两版") pointing to its original canonical item key.
func (m ItemMetadata) IsArchivedSnapshot() bool {
	return strings.TrimSpace(m.ArchivedOf) != ""
}

// DouyinVideoInfo records Douyin/Weibo/X single-file video gear/stream metadata and available gears.
type DouyinVideoInfo struct {
	MediaID        string   `json:"mediaId,omitempty"`
	File           string   `json:"file,omitempty"`
	Gear           string   `json:"gear,omitempty"`
	QualityName    string   `json:"qualityName,omitempty"`
	Codec          string   `json:"codec,omitempty"`
	DynamicRange   string   `json:"dynamicRange,omitempty"`
	Width          int      `json:"width,omitempty"`
	Height         int      `json:"height,omitempty"`
	FPS            int      `json:"fps,omitempty"`
	Bitrate        int64    `json:"bitrate,omitempty"`
	AvailableGears []string `json:"availableGears,omitempty"`
	// OriginalState records original-stream unavailability status ("unavailable")
	// paired with optional OriginalStateReason/OriginalStateAt/OriginalRetryCount
	// so proven preflight rejections stay permanent while transient 403/404/schema
	// rejections retry under bounded backoff (DEC-096, #299; item.json stays v1).
	OriginalState       string `json:"originalState,omitempty"`
	OriginalStateReason string `json:"originalStateReason,omitempty"`
	OriginalStateAt     string `json:"originalStateAt,omitempty"`
	OriginalRetryCount  int    `json:"originalRetryCount,omitempty"`
	// Checked* optionally record the highest remote stream claim already checked
	// when the server returned a lower-metric file on disk or upgrade fetch failed
	// (anti-loop ceiling; omitted when on-disk metrics satisfy the remote claim;
	// CheckedReason distinguishes permanent "verified_ceiling" from retryable
	// "fetch_failed"; item.json stays v1).
	CheckedWidth        int    `json:"checkedWidth,omitempty"`
	CheckedHeight       int    `json:"checkedHeight,omitempty"`
	CheckedTier         int    `json:"checkedTier,omitempty"`
	CheckedFPS          int    `json:"checkedFps,omitempty"`
	CheckedBitrate      int64  `json:"checkedBitrate,omitempty"`
	CheckedDynamicRange string `json:"checkedDynamicRange,omitempty"`
	CheckedReason       string `json:"checkedReason,omitempty"`
	CheckedAt           string `json:"checkedAt,omitempty"`
	CheckedRetryCount   int    `json:"checkedRetryCount,omitempty"`
}

// NotePageRecord records one ordered page of a Douyin/Weibo/X image or mixed note (image, motion live-photo, video/GIF, or unknown).
type NotePageRecord struct {
	Index             int              `json:"index"`
	Kind              string           `json:"kind"` // "image", "motion", "video", "unknown"
	MediaID           string           `json:"mediaId,omitempty"`
	GIF               bool             `json:"gif,omitempty"`
	FromOrigin        bool             `json:"fromOrigin,omitempty"`
	FromNestedOrigin  bool             `json:"fromNestedOrigin,omitempty"`
	UnknownKind       string           `json:"unknownKind,omitempty"`
	Image             string           `json:"image,omitempty"`
	NoWatermark       string           `json:"noWatermark,omitempty"`
	Cover             string           `json:"cover,omitempty"`
	Motion            string           `json:"motion,omitempty"`
	Video             string           `json:"video,omitempty"`
	Width             int              `json:"width,omitempty"`
	Height            int              `json:"height,omitempty"`
	CheckedWidth      int              `json:"checkedWidth,omitempty"`
	CheckedHeight     int              `json:"checkedHeight,omitempty"`
	CheckedReason     string           `json:"checkedReason,omitempty"`
	CheckedAt         string           `json:"checkedAt,omitempty"`
	CheckedRetryCount int              `json:"checkedRetryCount,omitempty"`
	Duration          int              `json:"duration,omitempty"`
	VideoInfo         *DouyinVideoInfo `json:"videoInfo,omitempty"`
}

// MusicInfo records the background music track of a Douyin note.
type MusicInfo struct {
	ID       string `json:"id,omitempty"`
	Title    string `json:"title,omitempty"`
	Author   string `json:"author,omitempty"`
	Duration int    `json:"duration,omitempty"`
	File     string `json:"file,omitempty"`
	Cover    string `json:"cover,omitempty"`
	Original bool   `json:"original,omitempty"`
}

type MediaFile struct {
	Role             string `json:"role"` // "cover", "video", "audio", "danmaku", "subtitle", "image", "image_nowm", "motion", "live_segment"
	Path             string `json:"path"` // relative to item directory
	GIF              bool   `json:"gif,omitempty"`
	FromOrigin       bool   `json:"fromOrigin,omitempty"`
	FromNestedOrigin bool   `json:"fromNestedOrigin,omitempty"`
	Bytes            int64  `json:"bytes"`
	SHA256           string `json:"sha256,omitempty"`
	Source           string `json:"source,omitempty"`
	Width            int    `json:"width,omitempty"`
	Height           int    `json:"height,omitempty"`
	Duration         int    `json:"duration,omitempty"`
	// Motion is the motion clip of a live photo (实况), relative to the item
	// directory; set on the still image.
	Motion string `json:"motion,omitempty"`
	// LocallyModified marks a registered file whose on-disk content diverged
	// from the original manifest SHA-256 (e.g. rotated/edited locally) yet
	// probed as valid decodable media. Optional; item.json stays version 1.
	LocallyModified bool `json:"locallyModified,omitempty"`
	// PreservedFromV1 marks a registered file carried forward from V1 by the
	// automatic swap fallback because V2 did not explicitly replace its slot.
	// Optional; item.json stays version 1.
	PreservedFromV1 bool `json:"preservedFromV1,omitempty"`
}

// VideoChapter records one chapter marker (看点) for a video part inside item.json.
// Optional; older item.json manifests omit it with full backward compatibility.
type VideoChapter struct {
	FromSec int    `json:"fromSec"`
	ToSec   int    `json:"toSec"`
	Title   string `json:"title"`
}

type VideoPartRecord struct {
	CID                int64              `json:"cid"`
	Page               int                `json:"page"`
	Title              string             `json:"title"`
	Duration           int                `json:"duration"`
	File               string             `json:"file"`
	Danmaku            string             `json:"danmaku,omitempty"`
	Subtitles          []string           `json:"subtitles,omitempty"`
	DanmakuState       string             `json:"danmakuState,omitempty"`
	SubtitleState      string             `json:"subtitleState,omitempty"`
	SubtitleIncludesAI bool               `json:"subtitleIncludesAi,omitempty"`
	SubtitleTracks     []PartSubtitleInfo `json:"subtitleTracks,omitempty"`
	ChaptersChecked    bool               `json:"chaptersChecked,omitempty"`
	Chapters           []VideoChapter     `json:"chapters,omitempty"`
	Video              PartVideoInfo      `json:"video"`
	Audio              PartAudioInfo      `json:"audio"`
	Available          PartAvailableInfo  `json:"available"`
}

type PartSubtitleInfo struct {
	Language string `json:"lan"`
	Name     string `json:"lanDoc"`
	AI       bool   `json:"ai"`
	VTT      string `json:"vtt"`
	SRT      string `json:"srt"`
}

type PartVideoInfo struct {
	Quality     int    `json:"quality"`
	QualityName string `json:"qualityName"`
	Gear        string `json:"gear,omitempty"`
	CodecID     int    `json:"codecid"`
	Codecs      string `json:"codecs"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	FrameRate   string `json:"frameRate,omitempty"`
	Bitrate     int64  `json:"bitrate,omitempty"`
}

type PartAudioInfo struct {
	Quality int    `json:"quality"`
	Name    string `json:"name"`
	SavedAs string `json:"savedAs"`
}

type PartAvailableInfo struct {
	AcceptQuality  []int    `json:"acceptQuality,omitempty"`
	AvailableGears []string `json:"availableGears,omitempty"`
	Formats        []string `json:"formats,omitempty"`
	Returned       []int    `json:"returned,omitempty"`
	BestVideo      int      `json:"bestVideo,omitempty"`
	BestAudio      int      `json:"bestAudio,omitempty"`
	HasDolby       bool     `json:"hasDolby,omitempty"`
	HasFlac        bool     `json:"hasFlac,omitempty"`
	ProbedAt       string   `json:"probedAt,omitempty"`
	Downgraded     bool     `json:"downgraded,omitempty"`
	DowngradeHint  string   `json:"downgradeHint,omitempty"`
}

// DotState represents the computed cache status indicator dot for an item (FR-CACHE-004).
type DotState struct {
	Key      string          `json:"key"`
	Dot      string          `json:"dot"`      // "none", "ring", "green", "yellow", "red"
	Label    string          `json:"label"`    // Accessible human-readable label
	Progress float64         `json:"progress"` // 0..1 when ring
	Missing  []MissingRecord `json:"missing,omitempty"`
	Upgrade  string          `json:"upgrade,omitempty"`
}

// DeletePlan describes the exact files and items that PlanDelete / PlanDeleteBatch / Delete / DeleteBatch will remove or preserve (FR-LIB-003, INV-09).
type DeletePlan struct {
	TargetKey             string   `json:"targetKey"`
	TargetKeys            []string `json:"targetKeys,omitempty"`
	ItemKeys              []string `json:"itemKeys"`
	RegisteredFiles       []string `json:"registeredFiles"`
	PreservedSharedVideos []string `json:"preservedSharedVideos,omitempty"`
	PreservedUserFiles    []string `json:"preservedUserFiles,omitempty"`
}

// AddRootReport summarizes the result of AddLibraryRoot (FR-LIB-006).
type AddRootReport struct {
	Root    string `json:"root"`
	Scanned int    `json:"scanned"`
	Added   int    `json:"added"`
	Skipped int    `json:"skipped"`
}

// FeedCursor represents a keyset pagination cursor (pub_ts, key).
type FeedCursor struct {
	PubTs int64  `json:"pubTs"`
	Key   string `json:"key"`
}

// FeedPageRequest specifies bidirectional keyset pagination parameters for the home feed (FR-FEED-001).
type FeedPageRequest struct {
	Since, Until int64       `json:"-"`
	WeiboType    string      `json:"-"`
	TextOnly     bool        `json:"-"`
	Cursor       *FeedCursor `json:"cursor,omitempty"`
	Direction    string      `json:"direction"` // "older" or "newer"
	Order        string      `json:"order"`     // "newest" or "oldest"
	Limit        int         `json:"limit"`
	Site         string      `json:"site,omitempty"`
	Authors      []int64     `json:"authors,omitempty"`
	AuthorRefs   []AuthorRef `json:"authorRefs,omitempty"`
	Kind         string      `json:"kind,omitempty"`
	CachedOnly   bool        `json:"cachedOnly,omitempty"`
}

// FeedPageResult contains a keyset-paginated slice of feed items and next/prev cursors.
type FeedPageResult struct {
	Items      []FeedEntry `json:"items"`
	NextCursor *FeedCursor `json:"nextCursor,omitempty"`
	PrevCursor *FeedCursor `json:"prevCursor,omitempty"`
	HasMore    bool        `json:"hasMore"`
}

// FeedEntry represents an item in the unified feed (online discovered + locally cached).
type FeedEntry struct {
	FeedKey          string `json:"feedKey"`
	Site             string `json:"site"`
	Kind             string `json:"kind"` // "video", "dynamic", "live"
	RawID            string `json:"rawId"`
	Mid              int64  `json:"mid"`
	AuthorUID        string `json:"authorUid,omitempty"`
	AuthorName       string `json:"authorName"`
	AuthorFace       string `json:"authorFace"`
	Title            string `json:"title"`
	Summary          string `json:"summary"`
	CoverURL         string `json:"coverUrl"`
	CanonicalURL     string `json:"canonicalUrl"`
	PubTs            int64  `json:"pubTs"`
	DiscoveredAt     string `json:"discoveredAt"`
	Cached           bool   `json:"cached"`
	CacheStatus      string `json:"cacheStatus,omitempty"`
	ItemKey          string `json:"itemKey,omitempty"`
	ItemDir          string `json:"itemDir,omitempty"`
	UpgradeAvailable bool   `json:"upgradeAvailable,omitempty"`
	UpgradeHint      string `json:"upgradeHint,omitempty"`
}

// FeedFilter specifies filtering criteria for querying the unified feed or local library.
type FeedFilter struct {
	Site string `json:"site,omitempty"` // "all"/"", "bilibili", "douyin", "weibo", "x"
	Kind string `json:"kind"`           // "all", "video", "dynamic", "live", "image", "forward"
	// ExcludeForward drops forwarded content from kind-specific lists (the
	// media library's 图片/视频 tabs; "转发" lists it separately, DEC-056).
	ExcludeForward bool `json:"excludeForward,omitempty"`
	// PausedAutoRecheckOnly restricts results to non-archived items whose
	// automatic recheck is currently paused (IsAutoRecheckSkipped(meta)).
	PausedAutoRecheckOnly bool `json:"pausedAutoRecheckOnly,omitempty"`
	// SincePubTs restricts ListItems to rows with pub_ts >= SincePubTs when > 0,
	// letting SQLite use idx_library_items_pub_ts for bounded time-window reads.
	SincePubTs int64 `json:"sincePubTs,omitempty"`
	UntilPubTs int64 `json:"untilPubTs,omitempty"`
	// MediaOnly applies the media grid eligibility check before pagination.
	MediaOnly bool `json:"mediaOnly,omitempty"`
	// MetaOnly skips per-item disk os.Lstat verification (refreshItemFileState)
	// in ListItems, returning indexed SQLite metadata directly.
	MetaOnly   bool        `json:"metaOnly,omitempty"`
	Mid        int64       `json:"mid"` // 0 means all creators
	AuthorUID  string      `json:"authorUid,omitempty"`
	Authors    []int64     `json:"authors,omitempty"`
	AuthorRefs []AuthorRef `json:"authorRefs,omitempty"`
	ItemKeys   []string    `json:"itemKeys,omitempty"`
	CachedOnly bool        `json:"cachedOnly"` // true = local library view
	Keyword    string      `json:"keyword"`
	Sort       string      `json:"sort,omitempty"` // "newest", "oldest"
	Limit      int         `json:"limit"`
	Offset     int         `json:"offset"`
}

// NormalizeAuthorUID resolves canonical (site, author_uid) from site, uid, and legacy mid.
func NormalizeAuthorUID(site, uid string, mid int64) (normSite, normUID string) {
	normSite = strings.ToLower(strings.TrimSpace(site))
	if normSite == "" {
		normSite = "bilibili"
	}
	normUID = strings.TrimSpace(uid)
	switch normSite {
	case "bilibili":
		if normUID == "" && mid > 0 {
			normUID = strconv.FormatInt(mid, 10)
		} else if n, err := strconv.ParseInt(normUID, 10, 64); err == nil && n > 0 {
			normUID = strconv.FormatInt(n, 10)
		}
	case "weibo":
		if normUID != "" {
			allDigits := true
			for _, r := range normUID {
				if r < '0' || r > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				if trimmed := strings.TrimLeft(normUID, "0"); trimmed != "" {
					normUID = trimmed
				}
			}
		}
	case "x":
		if normUID != "" {
			allDigits := true
			for _, r := range normUID {
				if r < '0' || r > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				if trimmed := strings.TrimLeft(normUID, "0"); trimmed != "" {
					if _, err := strconv.ParseUint(trimmed, 10, 64); err == nil {
						normUID = trimmed
					}
				}
			}
		}
	}
	return normSite, normUID
}

// AuthorHomeSeenKey returns the multi-site ui-state.json HomeSeen key for an unsubscribed creator.
func AuthorHomeSeenKey(site, uid string) string {
	normSite, normUID := NormalizeAuthorUID(site, uid, 0)
	if normUID == "" {
		return ""
	}
	return "author:" + normSite + ":" + normUID
}

// LookupAuthorHomeSeen reads the latest seen timestamp for (site, uid), falling back
// to legacy "mid:<uid>" entries for Bilibili authors.
func LookupAuthorHomeSeen(homeSeen map[string]int64, site, uid string) int64 {
	if len(homeSeen) == 0 {
		return 0
	}
	normSite, normUID := NormalizeAuthorUID(site, uid, 0)
	if normUID == "" {
		return 0
	}
	ts := homeSeen["author:"+normSite+":"+normUID]
	if normSite == "bilibili" {
		if legacy := homeSeen["mid:"+normUID]; legacy > ts {
			ts = legacy
		}
	}
	return ts
}

// ParseItemMetadata parses an item.json payload, tolerating both string and numeric timestamps/IDs from older versions.
func ParseItemMetadata(raw []byte) (ItemMetadata, error) {
	var flex struct {
		ItemMetadata
		RawAuthor struct {
			Site     string `json:"site"`
			UID      any    `json:"uid"`
			UniqueID string `json:"uniqueId"`
			Mid      any    `json:"mid"`
			Name     string `json:"name"`
			Face     string `json:"face"`
		} `json:"author"`
		RawLive *struct {
			LiveRecordingInfo
			RawRoomID    any    `json:"roomId"`
			RawSnakeRoom any    `json:"room_id"`
			RawWebRID    string `json:"webRid"`
			RawSnakeWeb  string `json:"web_rid"`
		} `json:"live"`
		RawVideos             []any `json:"videos"`
		RawPubTs              any   `json:"pubTs"`
		RawCachedAt           any   `json:"cachedAt"`
		RawUpgradeCheckedAt   any   `json:"upgradeCheckedAt"`
		RawRecheckedAt        any   `json:"recheckedAt"`
		RawQualityRecheckedAt any   `json:"qualityRecheckedAt"`
		RawEditTs             any   `json:"editTs"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&flex); err != nil {
		return ItemMetadata{}, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return ItemMetadata{}, fmt.Errorf("library: unexpected trailing data in item.json")
		}
		return ItemMetadata{}, err
	}
	meta := flex.ItemMetadata
	if meta.Version <= 0 {
		meta.Version = 1
	}
	meta.Site = strings.ToLower(strings.TrimSpace(meta.Site))
	if meta.Site == "" {
		meta.Site = "bilibili"
	}
	if meta.Site == "douyin" && strings.EqualFold(meta.Kind, "note") {
		meta.Kind = "dynamic"
	}
	meta.Author.Mid = parseFlexibleUnix(flex.RawAuthor.Mid)
	meta.Author.Site = strings.ToLower(strings.TrimSpace(flex.RawAuthor.Site))
	meta.Author.UID = parseFlexibleIDString(flex.RawAuthor.UID)
	meta.Author.UniqueID = strings.TrimSpace(flex.RawAuthor.UniqueID)
	meta.Author.Name = flex.RawAuthor.Name
	meta.Author.Face = flex.RawAuthor.Face
	if flex.RawLive != nil {
		lv := flex.RawLive.LiveRecordingInfo
		lv.RoomIDStr = strings.TrimSpace(lv.RoomIDStr)
		roomFromRaw := parseFlexibleIDString(flex.RawLive.RawRoomID)
		if roomFromRaw == "" {
			roomFromRaw = parseFlexibleIDString(flex.RawLive.RawSnakeRoom)
		}
		if lv.RoomIDStr == "" && roomFromRaw != "" {
			lv.RoomIDStr = roomFromRaw
		}
		// Prefer parsing numeric RoomID from RoomIDStr when non-empty so rows
		// previously rounded through float64 self-heal on load/save.
		if lv.RoomIDStr != "" {
			if n, err := strconv.ParseInt(lv.RoomIDStr, 10, 64); err == nil && n > 0 {
				lv.RoomID = n
			}
		}
		if lv.RoomID <= 0 && roomFromRaw != "" {
			if n, err := strconv.ParseInt(roomFromRaw, 10, 64); err == nil && n > 0 {
				lv.RoomID = n
			}
		}
		if lv.WebRID == "" {
			lv.WebRID = strings.TrimSpace(flex.RawLive.RawWebRID)
			if lv.WebRID == "" {
				lv.WebRID = strings.TrimSpace(flex.RawLive.RawSnakeWeb)
			}
		}
		meta.Live = &lv
	}
	meta.PubTs = parseFlexibleUnix(flex.RawPubTs)
	meta.CachedAt = parseFlexibleTimestamp(flex.RawCachedAt)
	meta.UpgradeCheckedAt = parseFlexibleTimestamp(flex.RawUpgradeCheckedAt)
	meta.RecheckedAt = parseFlexibleTimestamp(flex.RawRecheckedAt)
	meta.QualityRecheckedAt = parseFlexibleTimestamp(flex.RawQualityRecheckedAt)
	meta.EditTs = parseFlexibleUnix(flex.RawEditTs)
	if len(flex.RawVideos) > 0 {
		videos := make([]string, 0, len(flex.RawVideos))
		for _, v := range flex.RawVideos {
			switch tv := v.(type) {
			case string:
				if strings.TrimSpace(tv) != "" {
					videos = append(videos, strings.TrimSpace(tv))
				}
			case map[string]any:
				if bvid, ok := tv["bvid"].(string); ok && strings.TrimSpace(bvid) != "" {
					videos = append(videos, strings.TrimSpace(bvid))
				} else if id, ok := tv["id"].(string); ok && strings.TrimSpace(id) != "" {
					videos = append(videos, strings.TrimSpace(id))
				}
			}
		}
		meta.Videos = videos
	}
	if meta.Kind == "" || meta.ID == "" {
		return ItemMetadata{}, fmt.Errorf("library: item.json missing required kind or id")
	}
	meta.RawID = NormalizeRawID(meta.Kind, meta.ID)
	if meta.Site == "weibo" && meta.Kind == "video" {
		meta.RawID = strings.ReplaceAll(meta.RawID, ":", "_")
	}
	meta.ItemKey = CanonicalItemKey(meta.Site, meta.Kind, meta.RawID)
	SanitizeItemMetadata(&meta)
	if meta.Status == "" {
		meta.Status = "complete"
	}
	return meta, nil
}

// ValidateCanonicalItemKey validates raw as a canonical "<site>:<kind>:<raw_id>"
// item key for supported sites/kinds and returns the normalized key and true, or
// ("", false) when invalid or containing unsafe characters/markers.
func ValidateCanonicalItemKey(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 200 {
		return "", false
	}
	if isRemoteOrSignedURL(trimmed) || hasSignedOrQueryMarkers(trimmed) || containsXForbiddenTextMarkers(trimmed) {
		return "", false
	}
	parts := strings.SplitN(trimmed, ":", 3)
	if len(parts) != 3 {
		return "", false
	}
	site := strings.ToLower(strings.TrimSpace(parts[0]))
	switch site {
	case "bilibili", "douyin", "weibo", "x":
	default:
		return "", false
	}
	kind := strings.ToLower(strings.TrimSpace(parts[1]))
	if site == "douyin" && kind == "note" {
		kind = "dynamic"
	}
	switch kind {
	case "video", "dynamic", "live":
	default:
		return "", false
	}
	rawID := strings.TrimSpace(parts[2])
	if site == "weibo" && kind == "video" {
		rawID = strings.ReplaceAll(rawID, ":", "_")
	}
	if rawID == "" || NormalizeRawID(kind, rawID) != rawID {
		return "", false
	}
	if err := ValidateSafeIDSegment(rawID); err != nil {
		return "", false
	}
	return site + ":" + kind + ":" + rawID, true
}

// NormalizeDisplayTypeLabel returns the user-facing type label for a cached
// item, upgrading legacy X quote manifests (persisted before DEC-091 with
// TypeLabel "转发" or empty) to "引用帖子" while keeping pure retweets
// ("RT @..." or empty outer text) distinct from quote posts.
func (m ItemMetadata) NormalizeDisplayTypeLabel() string {
	lbl := strings.TrimSpace(m.TypeLabel)
	if strings.EqualFold(strings.TrimSpace(m.Site), "x") && m.Kind == "dynamic" {
		trimmedText := strings.TrimSpace(m.Text)
		isQuote := m.Origin != nil && trimmedText != "" && !strings.HasPrefix(trimmedText, "RT @")
		if lbl == "转发" && isQuote {
			return "引用帖子"
		}
		if lbl == "" {
			if m.Article != nil {
				return "文章"
			}
			if isQuote {
				return "引用帖子"
			}
			if (m.Via != nil && m.Via.Reason == ViaForward) || m.Origin != nil {
				return "转发帖子"
			}
			return "帖子"
		}
	}
	return lbl
}

func parseFlexibleIDString(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case json.Number:
		s := strings.TrimSpace(val.String())
		if s == "" {
			return ""
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			if n > 0 {
				return strconv.FormatInt(n, 10)
			}
			return ""
		}
		if u, err := strconv.ParseUint(s, 10, 64); err == nil {
			if u > 0 {
				return strconv.FormatUint(u, 10)
			}
			return ""
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 && f < 0x1p63 {
			if n := int64(f); n > 0 {
				return strconv.FormatInt(n, 10)
			}
		}
	case float64:
		if !math.IsNaN(val) && !math.IsInf(val, 0) && val > 0 && val < 0x1p63 {
			if n := int64(val); n > 0 {
				return strconv.FormatInt(n, 10)
			}
		}
	case int64:
		if val > 0 {
			return strconv.FormatInt(val, 10)
		}
	}
	return ""
}

func parseFlexibleUnix(v any) int64 {
	switch val := v.(type) {
	case json.Number:
		s := strings.TrimSpace(val.String())
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= -0x1p63 && f < 0x1p63 {
			return int64(f)
		}
	case float64:
		if !math.IsNaN(val) && !math.IsInf(val, 0) && val >= -0x1p63 && val < 0x1p63 {
			return int64(val)
		}
	case int64:
		return val
	case string:
		s := strings.TrimSpace(val)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.Unix()
		}
	}
	return 0
}

func parseFlexibleTimestamp(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case json.Number:
		s := strings.TrimSpace(val.String())
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			if n <= 0 {
				return ""
			}
			return time.Unix(n, 0).UTC().Format(time.RFC3339)
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 && f < 0x1p63 {
			if sec := int64(f); sec > 0 {
				return time.Unix(sec, 0).UTC().Format(time.RFC3339)
			}
		}
	case float64:
		if !math.IsNaN(val) && !math.IsInf(val, 0) && val > 0 && val < 0x1p63 {
			if sec := int64(val); sec > 0 {
				return time.Unix(sec, 0).UTC().Format(time.RFC3339)
			}
		}
	case int64:
		if val <= 0 {
			return ""
		}
		return time.Unix(val, 0).UTC().Format(time.RFC3339)
	}
	return ""
}
