// Package companionapi defines the shared, stdlib-only wire contract between
// the desktop TRACE companion server (internal/companion) and mobile clients
// (internal/companionclient, cmd/trace-mobile). See docs/design/mobile.md §4–§6.
package companionapi

import (
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Protocol constants (docs/design/mobile.md §3, §4, §5).
const (
	ProtocolVersion = "1"

	HeaderProtocol       = "X-Trace-Companion-Protocol"
	HeaderVersion        = "X-Trace-Version"
	HeaderChannel        = "X-Trace-Channel"
	HeaderPairSecret     = "X-Trace-Pair-Secret"
	HeaderLivePart       = "X-Trace-Live-Part"
	HeaderLiveBytes      = "X-Trace-Live-Bytes"
	HeaderAPKSHA256      = "X-Trace-APK-SHA256"
	HeaderAPKVersionCode = "X-Trace-APK-Version-Code"

	DefaultStablePort = 47381

	APIPrefix = "/api/v1/"

	// MaxBodyBytes bounds every JSON request body (docs/design/mobile.md §5.1).
	MaxBodyBytes = 64 << 10

	// MaxDevices is the maximum number of simultaneously paired mobile devices.
	MaxDevices = 5

	// Pairing timeouts and retry limits (docs/design/mobile.md §4).
	PairCodeTTL            = 5 * time.Minute
	PairConfirmTTL         = 2 * time.Minute
	PairPollMaxWait        = 60 * time.Second
	PairShortCodeMaxErrors = 5

	// WebSocket event streaming limits (docs/design/mobile.md §5.4).
	EventQueueLimit = 256
	WSPingInterval  = 5 * time.Second
	WSPongTimeout   = 15 * time.Second
)

// Only the installed application participates in mobile pairing and updates.
const (
	ChannelStable        = "stable"
	AndroidPackageStable = "app.desktop.trace"
)

func NormalizeChannel(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "stable", "release":
		return ChannelStable, true
	default:
		return "", false
	}
}

func AndroidPackageForChannel(channel string) (string, bool) {
	if _, ok := NormalizeChannel(channel); !ok {
		return "", false
	}
	return AndroidPackageStable, true
}

// CompareAppVersion compares two TRACE application version strings (SemVer with
// optional leading "v" and optional pre-release such as "-dev.202612171430")
// returning -1 if a < b, 0 if a == b, or +1 if a > b.
// Build metadata ("+...") is ignored per SemVer 2.0.0.
func CompareAppVersion(a, b string) int {
	pa, okA := parseAppVersion(a)
	pb, okB := parseAppVersion(b)
	if !okA && !okB {
		return strings.Compare(strings.TrimSpace(a), strings.TrimSpace(b))
	}
	if okA != okB {
		if okA {
			return 1
		}
		return -1
	}
	maxCore := len(pa.core)
	if len(pb.core) > maxCore {
		maxCore = len(pb.core)
	}
	for i := 0; i < maxCore; i++ {
		var va, vb string
		if i < len(pa.core) {
			va = pa.core[i]
		} else {
			va = "0"
		}
		if i < len(pb.core) {
			vb = pb.core[i]
		} else {
			vb = "0"
		}
		if cmp := compareDecimalStrings(va, vb); cmp != 0 {
			return cmp
		}
	}
	// Release without pre-release sorts higher than pre-release of the same core.
	if len(pa.pre) == 0 && len(pb.pre) == 0 {
		return 0
	}
	if len(pa.pre) == 0 {
		return 1
	}
	if len(pb.pre) == 0 {
		return -1
	}
	minPre := len(pa.pre)
	if len(pb.pre) < minPre {
		minPre = len(pb.pre)
	}
	for i := 0; i < minPre; i++ {
		ia, ib := pa.pre[i], pb.pre[i]
		if ia == ib {
			continue
		}
		numA, numB := isASCIIUnsignedInt(ia), isASCIIUnsignedInt(ib)
		switch {
		case numA && numB:
			if cmp := compareDecimalStrings(ia, ib); cmp != 0 {
				return cmp
			}
		case numA && !numB:
			return -1
		case !numA && numB:
			return 1
		default:
			if ia < ib {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(pa.pre) < len(pb.pre):
		return -1
	case len(pa.pre) > len(pb.pre):
		return 1
	default:
		return 0
	}
}

type parsedAppVersion struct {
	core []string
	pre  []string
}

func parseAppVersion(raw string) (parsedAppVersion, bool) {
	s := strings.TrimSpace(raw)
	if len(s) > 1 && (s[0] == 'v' || s[0] == 'V') && s[1] >= '0' && s[1] <= '9' {
		s = s[1:]
	}
	if s == "" {
		return parsedAppVersion{}, false
	}
	// Strip SemVer build metadata (+...).
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	coreStr, preStr, hasPre := strings.Cut(s, "-")
	coreParts := strings.Split(coreStr, ".")
	if len(coreParts) == 0 {
		return parsedAppVersion{}, false
	}
	for _, p := range coreParts {
		if !isASCIIUnsignedInt(p) {
			return parsedAppVersion{}, false
		}
	}
	var preParts []string
	if hasPre && preStr != "" {
		preParts = strings.Split(preStr, ".")
	}
	return parsedAppVersion{core: coreParts, pre: preParts}, true
}

func isASCIIUnsignedInt(s string) bool {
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

func compareDecimalStrings(a, b string) int {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if a == "" {
		a = "0"
	}
	if b == "" {
		b = "0"
	}
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// Endpoint paths under /api/v1/ (docs/design/mobile.md §4, §5.2, §5.3).
const (
	PathPair           = APIPrefix + "pair"
	PathPairPollPrefix = APIPrefix + "pair/"

	PathMobileLogs        = APIPrefix + "mobile/logs"
	PathStatus            = APIPrefix + "status"
	PathFeed              = APIPrefix + "feed"
	PathFeedSubscriptions = APIPrefix + "feed/subscriptions"
	PathFeedSeen          = APIPrefix + "feed/seen"
	PathFeedPosition      = APIPrefix + "feed/position"

	PathLibrary            = APIPrefix + "library"
	PathLibraryItemsPrefix = APIPrefix + "library/items/"
	PathMediaPrefix        = APIPrefix + "media/"
	PathAvatarPrefix       = APIPrefix + "avatars/"

	PathSubscriptions         = APIPrefix + "subscriptions"
	PathSubscriptionsPrefix   = APIPrefix + "subscriptions/"
	PathSubscriptionsAccounts = APIPrefix + "subscriptions/accounts"

	PathTasksDownloads                  = APIPrefix + "tasks/downloads"
	PathTasksDownloadsPrefix            = APIPrefix + "tasks/downloads/"
	PathTasksDownloadsClearFinished     = APIPrefix + "tasks/downloads/clear-finished"
	PathTasksDownloadsKeepLocalDegraded = APIPrefix + "tasks/downloads/keep-local-degraded"

	PathTasksQueues       = APIPrefix + "tasks/queues"
	PathTasksQueuesPrefix = APIPrefix + "tasks/queues/"

	PathLiveStart            = APIPrefix + "live/start"
	PathLiveRecordings       = APIPrefix + "live/recordings"
	PathLiveRecordingsPrefix = APIPrefix + "live/recordings/"
	PathLiveIncidents        = APIPrefix + "live/incidents"

	PathChecks        = APIPrefix + "checks"
	PathChecksAccount = APIPrefix + "checks/account"
	PathChecksCancel  = APIPrefix + "checks/cancel"
	PathChecksPlan    = APIPrefix + "checks/plan"

	PathConflicts       = APIPrefix + "conflicts"
	PathConflictsPrefix = APIPrefix + "conflicts/"
	PathParseAndCache   = APIPrefix + "parse-and-cache"
	PathTransfers       = APIPrefix + "transfers"
	PathDevicesSelf     = APIPrefix + "devices/self"
	PathEvents          = APIPrefix + "events"
	PathMobileUpdate    = APIPrefix + "mobile/update"
	PathMobileUpdateAPK = APIPrefix + "mobile/update/apk"
)

// Additive v2 capability identifiers advertised in StatusResponse.Capabilities (FR-MOB-030, DEC-110).
// ProtocolVersion remains "1" for full backward compatibility with v1 clients.
const (
	CapParseAndCache    = "parse_and_cache"
	CapSubscriptionTags = "subscription_tags"
	CapConflictResolve  = "conflict_resolve"
	CapPlaybackExtras   = "playback_extras"
	CapLivePreview      = "live_preview"
	CapMDNS             = "mdns"
	CapPreventSleep     = "prevent_sleep"
	CapMobileUpdate     = "mobile_update"
)

// V2Capabilities returns the full list of additive v2 capabilities in stable order.
func V2Capabilities() []string {
	return []string{
		CapParseAndCache,
		CapSubscriptionTags,
		CapConflictResolve,
		CapPlaybackExtras,
		CapLivePreview,
		CapMDNS,
		CapPreventSleep,
		CapMobileUpdate,
	}
}

// LAN mDNS / DNS-SD auto-discovery constants (FR-MOB-030).
// TXT records carry strictly non-sensitive ASCII metadata (zero tokens, secrets, cookies, or paths).
const (
	MDNSServiceType = "_trace-companion._tcp"
	MDNSServiceFull = "_trace-companion._tcp.local."
	MDNSTXTNode     = "node"
	MDNSTXTChannel  = "channel"
	MDNSTXTProto    = "proto"
	MDNSTXTVersion  = "v"
)

// Subscription atomic capability tag IDs (mirrors internal/subscription DEC-070).
const (
	TagScheduledCheck = "scheduled_check"
	TagCacheVideo     = "cache_video"
	TagCacheDraw      = "cache_draw"
	TagCacheWord      = "cache_word"
	TagCacheForward   = "cache_forward"
	TagFullCache      = "full_cache"
	TagAutoRecord     = "auto_record"
)

// Subscription intent-based tracking preset IDs (mirrors internal/subscription DEC-080).
const (
	PresetFullArchive = "full_archive"
	PresetFollowCache = "follow_cache"
	PresetCheckOnly   = "check_only"
	PresetManual      = "manual"
	PresetCustom      = "custom"
)

// Content conflict resolution choices (mirrors internal/service).
const (
	ConflictKeepBoth  = "keep_both"
	ConflictKeepLocal = "keep_local"
	ConflictUseRemote = "use_remote"
)

// Download task action names for POST /api/v1/tasks/downloads/{id}/{action}.
const (
	TaskActionPause         = "pause"
	TaskActionResume        = "resume"
	TaskActionCancel        = "cancel"
	TaskActionRetry         = "retry"
	TaskActionRemove        = "remove"
	TaskActionKeepLocal     = "keep-local"
	TaskActionAcceptPartial = "accept-partial"
	TaskActionExclude       = "exclude"
)

// Path builder helpers escape path segments consistently across server and client.

func PairPollPath(pairID string) string {
	return PathPairPollPrefix + url.PathEscape(pairID)
}

func LibraryItemPath(key string) string {
	return PathLibraryItemsPrefix + url.PathEscape(key)
}

func MediaPath(key, relPath string) string {
	clean := strings.TrimPrefix(strings.ReplaceAll(relPath, "\\", "/"), "/")
	parts := strings.Split(clean, "/")
	escaped := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		escaped = append(escaped, url.PathEscape(p))
	}
	return PathMediaPrefix + url.PathEscape(key) + "/" + strings.Join(escaped, "/")
}

func AvatarPath(site, uid string) string {
	return PathAvatarPrefix + url.PathEscape(site) + "/" + url.PathEscape(uid)
}

func SubscriptionPath(id string) string {
	return PathSubscriptionsPrefix + url.PathEscape(id)
}

func SubscriptionTagsPath(id string) string {
	return PathSubscriptionsPrefix + url.PathEscape(id) + "/tags"
}

func ConflictResolvePath(id string) string {
	return PathConflictsPrefix + url.PathEscape(id) + "/resolve"
}

func DownloadTaskPath(id string) string {
	return PathTasksDownloadsPrefix + url.PathEscape(id)
}

func DownloadTaskActionPath(id, action string) string {
	return PathTasksDownloadsPrefix + url.PathEscape(id) + "/" + url.PathEscape(action)
}

func CacheQueueActionPath(id, action string) string {
	return PathTasksQueuesPrefix + url.PathEscape(id) + "/" + url.PathEscape(action)
}

func LiveRecordingStopPath(id string) string {
	return PathLiveRecordingsPrefix + url.PathEscape(id) + "/stop"
}

func LiveRecordingPreviewPath(id string) string {
	return PathLiveRecordingsPrefix + url.PathEscape(id) + "/preview"
}

func LiveRecordingPreviewHLSPath(id string) string {
	return PathLiveRecordingsPrefix + url.PathEscape(id) + "/preview.m3u8"
}

// MobileUpdateAPKPath returns the APK download endpoint path with an optional
// expected SHA-256 query guard to prevent resuming across a replaced package.
func MobileUpdateAPKPath(expectedSHA256 string) string {
	sha := strings.ToLower(strings.TrimSpace(expectedSHA256))
	if sha == "" {
		return PathMobileUpdateAPK
	}
	return PathMobileUpdateAPK + "?sha256=" + url.QueryEscape(sha)
}

// Machine-readable error codes returned in ErrorBody.Error.Code.
const (
	CodeUnauthorized     = "unauthorized"
	CodeForbiddenSource  = "forbidden_source"
	CodeNotFound         = "not_found"
	CodeProtocolMismatch = "protocol_mismatch"
	CodeChannelMismatch  = "channel_mismatch"
	CodeDeviceLimit      = "device_limit"
	CodeConflict         = "conflict"
	CodeRateLimited      = "rate_limited"
	CodeTooLarge         = "too_large"
	CodeBadRequest       = "bad_request"
	CodeInvalidCode      = "invalid_code"
	CodePairRejected     = "pair_rejected"
	CodePairExpired      = "pair_expired"
	CodeAuthRequired     = "auth_required"
	CodeRiskControl      = "risk_control"
	CodeUnsupported      = "unsupported"
	CodeUnavailable      = "unavailable"
	CodeInternal         = "internal"
)

// ErrorDetail carries structured error fields for client classification (design §5.1, §5.3, §8).
type ErrorDetail struct {
	Code           string `json:"code"`
	Message        string `json:"message"`
	Site           string `json:"site,omitempty"`
	ServerVersion  string `json:"serverVersion,omitempty"`
	ServerProtocol string `json:"serverProtocol,omitempty"`
	ServerChannel  string `json:"serverChannel,omitempty"`
	ClientVersion  string `json:"clientVersion,omitempty"`
	ClientProtocol string `json:"clientProtocol,omitempty"`
	ClientChannel  string `json:"clientChannel,omitempty"`
	RetryAfterSecs int    `json:"retryAfterSecs,omitempty"`
}

// ErrorBody is the JSON envelope of every error response.
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// MobileLogBatch carries structured diagnostics only. No request paths or error text.
type MobileLogBatch struct {
	Events       []MobileLogEvent `json:"events"`
	Requests     int64            `json:"requests"`
	Retries      int64            `json:"retries"`
	MediaBytes   int64            `json:"mediaBytes"`
	RangeResumes int64            `json:"rangeResumes"`
}

// All fields are bounded or enumerated. No URLs, headers, or error strings.
type MobileLogEvent struct {
	Resource string `json:"resource,omitempty"`
	Stage    string `json:"stage,omitempty"`
	Status   int    `json:"status,omitempty"`
	Range    bool   `json:"range,omitempty"`
	Count    int    `json:"count,omitempty"`
	Unix     int64  `json:"unix"`
	Area     string `json:"area"`
	Kind     string `json:"kind"`
}

const MaxMobileLogEvents = 32
const HeaderMediaFailure = "X-Trace-Media-Failure"

func ValidMobileLogStage(stage string) bool {
	switch stage {
	case "", "request", "response", "read", "resume", "lookup", "open", "stat", "resize", "missing", "permission":
		return true
	default:
		return false
	}
}

func ValidMobileLogEvents(events []MobileLogEvent) bool {
	for _, event := range events {
		if (event.Status != 0 && (event.Status < 100 || event.Status > 599)) || event.Count < 0 || event.Count > 9999 {
			return false
		}
		switch event.Resource {
		case "", "avatar", "thumbnail", "image", "file", "live", "danmaku", "subtitle":
		default:
			return false
		}
		if !ValidMobileLogStage(event.Stage) {
			return false
		}
		switch event.Area {
		case "session", "api", "image", "media":
		default:
			return false
		}
		switch event.Kind {
		case "connected", "tcp_refused", "unreachable", "phone_offline", "cert_changed", "unauthorized", "forbidden_source", "protocol_mismatch", "rate_limited", "desktop_logged_out", "channel_mismatch", "device_limit", "server_error", "other":
		default:
			return false
		}
	}
	return true
}

func SubscriptionLinksPath(id string) string { return SubscriptionPath(id) + "/links" }

func AccountBioPath(id, key string, version int) string {
	return SubscriptionPath(id) + "/bio?account=" + url.QueryEscape(key) + "&version=" + strconv.Itoa(version)
}
