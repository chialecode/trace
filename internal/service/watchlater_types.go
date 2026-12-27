package service

import (
	"context"
	"strings"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
)

const (
	watchLaterDBFileName             = "watchlater.db"
	watchLaterDBSchemaVersion        = 1
	watchLaterRootsFileName          = "watchlater-roots.json"
	watchLaterPendingDeletesFileName = "watchlater-pending-deletes.json"
)

// Watch-Later inbox_state values (todo lifecycle axis).
// WatchLaterInboxDone is a legacy DB value retained for backward compatibility;
// Watch Later treats existing "done" rows as active items in "待整理".
const (
	WatchLaterInboxUnread     = "unread"
	WatchLaterInboxInProgress = "in_progress"
	WatchLaterInboxDone       = "done"
	WatchLaterInboxDismissed  = "dismissed"
	WatchLaterInboxPromoted   = "promoted"
)

const (
	WatchLaterRetryOnSync = "retry_on_sync"
	WatchLaterIgnored     = "ignored"
)

// Watch-Later cache_state values (offline payload axis).
const (
	WatchLaterCacheQueued          = "queued"
	WatchLaterCacheDownloading     = "downloading"
	WatchLaterCacheCached          = "cached"
	WatchLaterCachePartial         = "partial"
	WatchLaterCacheFailed          = "failed"
	WatchLaterCacheLibraryRef      = "library_ref"
	WatchLaterCacheNeverCachedDead = "never_cached_dead"
)

// Watch-Later remote_state values (upstream reconciliation axis).
const (
	WatchLaterRemoteActive              = "active"
	WatchLaterRemoteUpstreamDeleted     = "upstream_deleted"
	WatchLaterRemoteUpstreamUnavailable = "upstream_private_or_unavailable"
	WatchLaterRemoteRemovedFromAccount  = "removed_from_account"
	WatchLaterRemoteMissingUnconfirmed  = "missing_unconfirmed"
	WatchLaterRemoteBeyondWindow        = "beyond_window"
	WatchLaterRemoteLocalOnly           = "local_only"
)

// Watch-Later paced verification task states.
const (
	WatchLaterVerifyIdle      = "idle"
	WatchLaterVerifyRunning   = "running"
	WatchLaterVerifyPaused    = "paused"
	WatchLaterVerifyCompleted = "completed"
	WatchLaterVerifyCanceled  = "canceled"
)

// Watch-Later paced verification per-item states.
const (
	WatchLaterVerifyItemPending  = "pending"
	WatchLaterVerifyItemChecking = "checking"
	WatchLaterVerifyItemDone     = "done"
	WatchLaterVerifyItemSkipped  = "skipped"
)

// Watch-Later sync status values per site.
const (
	WatchLaterSyncIdle          = "idle"
	WatchLaterSyncSyncing       = "syncing"
	WatchLaterSyncOK            = "ok"
	WatchLaterSyncPausedQuota   = "paused_quota"
	WatchLaterSyncPausedBackoff = "paused_backoff"
	WatchLaterSyncError         = "error"
)

// Watch-Later batch cleanup modes.
const (
	WatchLaterCleanModeDone               = "done"
	WatchLaterCleanModeRemovedFromAccount = "removed_from_account"
)

// Watch-Later list filter groups.
const (
	WatchLaterGroupAll         = "all"
	WatchLaterGroupTodo        = "todo"
	WatchLaterGroupUnread      = "unread"
	WatchLaterGroupInProgress  = "in_progress"
	WatchLaterGroupRescued     = "rescued"
	WatchLaterGroupRemoved     = "removed"
	WatchLaterGroupUnconfirmed = "unconfirmed"
	WatchLaterGroupCaching     = "caching"
	WatchLaterGroupDone        = "done"
	WatchLaterGroupPromoted    = "promoted"
	WatchLaterGroupDismissed   = "dismissed"
)

// IsWatchLaterRescuedOffline reports the derived protected-orphan status:
// the item has locally cached media in Watch-Later while the upstream source
// is already deleted or unavailable/private.
func IsWatchLaterRescuedOffline(cacheState, remoteState string) bool {
	cached := cacheState == WatchLaterCacheCached || cacheState == WatchLaterCachePartial
	dead := remoteState == WatchLaterRemoteUpstreamDeleted || remoteState == WatchLaterRemoteUpstreamUnavailable
	return cached && dead
}

func isWatchLaterValidInboxState(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case WatchLaterInboxUnread, WatchLaterInboxInProgress, WatchLaterInboxDone, WatchLaterInboxDismissed, WatchLaterInboxPromoted:
		return true
	default:
		return false
	}
}

func isWatchLaterEditableInboxState(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case WatchLaterInboxUnread, WatchLaterInboxInProgress:
		return true
	default:
		return false
	}
}

// WatchLaterItemDTO represents one Watch-Later inbox entry exposed to Desktop UI.
type WatchLaterItemDTO struct {
	TaskAction          string                `json:"taskAction,omitempty"`
	ItemKey             string                `json:"itemKey"`
	Site                string                `json:"site"`
	Kind                string                `json:"kind"`
	RawID               string                `json:"rawId"`
	AltID               string                `json:"altId,omitempty"`
	AuthorUID           string                `json:"authorUid,omitempty"`
	AuthorName          string                `json:"authorName,omitempty"`
	AuthorUniqueID      string                `json:"authorUniqueId,omitempty"`
	Title               string                `json:"title,omitempty"`
	CanonicalURL        string                `json:"canonicalUrl,omitempty"`
	MediaKind           string                `json:"mediaKind,omitempty"`
	CoverRel            string                `json:"coverRel,omitempty"`
	BookmarkedAt        int64                 `json:"bookmarkedAt,omitempty"`
	PubTs               int64                 `json:"pubTs,omitempty"`
	InboxState          string                `json:"inboxState"`
	CacheState          string                `json:"cacheState"`
	RemoteState         string                `json:"remoteState"`
	RescuedOffline      bool                  `json:"rescuedOffline"`
	ResumeSec           float64               `json:"resumeSec,omitempty"`
	ResumePart          int                   `json:"resumePart,omitempty"`
	ResumePage          int                   `json:"resumePage,omitempty"`
	Pinned              bool                  `json:"pinned,omitempty"`
	Note                string                `json:"note,omitempty"`
	SizeBytes           int64                 `json:"sizeBytes,omitempty"`
	DurationSec         int                   `json:"durationSec,omitempty"`
	MissingStrikes      int                   `json:"missingStrikes,omitempty"`
	LibraryRefKey       string                `json:"libraryRefKey,omitempty"`
	LastError           string                `json:"lastError,omitempty"`
	CacheProgress       float64               `json:"cacheProgress,omitempty"`
	DiscoveredAt        string                `json:"discoveredAt,omitempty"`
	UpdatedAt           string                `json:"updatedAt,omitempty"`
	SubscribedOwnerID   string                `json:"subscribedOwnerId,omitempty"`
	SubscribedOwnerName string                `json:"subscribedOwnerName,omitempty"`
	CachedItem          *library.ItemMetadata `json:"cachedItem,omitempty"`
}

// WatchLaterListFilter controls filtering, searching, sorting, and pagination
// for ListWatchLater.
type WatchLaterListFilter struct {
	Group          string `json:"group,omitempty"`
	Site           string `json:"site,omitempty"`
	MediaKind      string `json:"mediaKind,omitempty"`
	DurationBucket string `json:"durationBucket,omitempty"` // "", "all", "short" (<5m), "medium" (5-30m), "long" (>30m)
	AuthorUID      string `json:"authorUid,omitempty"`
	Keyword        string `json:"keyword,omitempty"`
	Sort           string `json:"sort,omitempty"` // "bookmarked_desc" (default), "bookmarked_asc", "size_desc", "duration_asc", "duration_desc", "updated_desc"
	Limit          int    `json:"limit,omitempty"`
	Offset         int    `json:"offset,omitempty"`
}

// WatchLaterListResult is one paginated page of Watch-Later items.
type WatchLaterListResult struct {
	Items   []WatchLaterItemDTO `json:"items"`
	Total   int                 `json:"total"`
	HasMore bool                `json:"hasMore"`
}

// WatchLaterAuthorDTO aggregates active Watch-Later entries per (site, authorUid)
// for the source filter and subscription promotion picker.
type WatchLaterAuthorDTO struct {
	Site               string `json:"site"`
	AuthorUID          string `json:"authorUid"`
	AuthorName         string `json:"authorName"`
	AuthorUniqueID     string `json:"authorUniqueId,omitempty"`
	TotalCount         int    `json:"totalCount"`
	CachedCount        int    `json:"cachedCount"`
	RescuedCount       int    `json:"rescuedCount"`
	TotalBytes         int64  `json:"totalBytes"`
	LatestBookmarkedAt int64  `json:"latestBookmarkedAt,omitempty"`
	Subscribed         bool   `json:"subscribed,omitempty"`
	OwnerSubID         string `json:"ownerSubId,omitempty"`
	OwnerSubName       string `json:"ownerSubName,omitempty"`
}

// WatchLaterAuthorCountDTO is the <1ms indexed count returned for the
// "加入订阅" dialog to show promotable cached Watch-Later items.
type WatchLaterAuthorCountDTO struct {
	Site         string `json:"site"`
	AuthorUID    string `json:"authorUid"`
	TotalCount   int    `json:"totalCount"`
	CachedCount  int    `json:"cachedCount"`
	RescuedCount int    `json:"rescuedCount"`
	TotalBytes   int64  `json:"totalBytes"`
}

// WatchLaterStatsDTO summarizes Watch-Later counts and independent disk usage.
type WatchLaterStatsDTO struct {
	TotalActive             int            `json:"totalActive"`
	TodoCount               int            `json:"todoCount"`
	DoneCount               int            `json:"doneCount"`
	RescuedOrphanCount      int            `json:"rescuedOrphanCount"`
	RemovedFromAccountCount int            `json:"removedFromAccountCount"`
	UnconfirmedCount        int            `json:"unconfirmedCount"`
	CachingCount            int            `json:"cachingCount"`
	FailedCount             int            `json:"failedCount"`
	LibraryRefCount         int            `json:"libraryRefCount"`
	TotalBytes              int64          `json:"totalBytes"`
	Dir                     string         `json:"dir,omitempty"`
	BySite                  map[string]int `json:"bySite,omitempty"`
}

// WatchLaterSyncSiteState is the persisted per-site sync status row.
type WatchLaterSyncSiteState struct {
	Site              string `json:"site"`
	Enabled           bool   `json:"enabled"`
	LoggedIn          bool   `json:"loggedIn"`
	LastIncrementalAt string `json:"lastIncrementalAt,omitempty"`
	LastFullSyncAt    string `json:"lastFullSyncAt,omitempty"`
	Status            string `json:"status"`
	LastError         string `json:"lastError,omitempty"`
	LastSeenCount     int    `json:"lastSeenCount,omitempty"`
	LastNewCount      int    `json:"lastNewCount,omitempty"`
	SuddenEmptyCount  int    `json:"suddenEmptyCount,omitempty"`
	UpdatedAt         string `json:"updatedAt,omitempty"`
}

// WatchLaterSyncSiteResult describes one site's outcome during SyncWatchLaterNow.
type WatchLaterSyncSiteResult struct {
	Site                      string `json:"site"`
	Full                      bool   `json:"full"`
	CompleteSyncGatePassed    bool   `json:"completeSyncGatePassed,omitempty"`
	PagesFetched              int    `json:"pagesFetched"`
	SeenCount                 int    `json:"seenCount"`
	NewCount                  int    `json:"newCount"`
	LibraryRefDedupCount      int    `json:"libraryRefDedupCount,omitempty"`
	AutoEnqueuedCount         int    `json:"autoEnqueuedCount,omitempty"`
	TombstoneDeletedCount     int    `json:"tombstoneDeletedCount,omitempty"`
	TombstoneUnavailableCount int    `json:"tombstoneUnavailableCount,omitempty"`
	BeyondWindowCount         int    `json:"beyondWindowCount,omitempty"`
	DisappearedCount          int    `json:"disappearedCount,omitempty"`
	StoppedEarly              bool   `json:"stoppedEarly,omitempty"`
	Error                     string `json:"error,omitempty"`
}

// WatchLaterSyncResult aggregates outcomes across all synced sites.
type WatchLaterSyncResult struct {
	Sites             []WatchLaterSyncSiteResult `json:"sites"`
	TotalNew          int                        `json:"totalNew"`
	TotalTombstones   int                        `json:"totalTombstones"`
	TotalQueuedVerify int                        `json:"totalQueuedVerify"`
	VerifyTask        *WatchLaterVerifyStatusDTO `json:"verifyTask,omitempty"`
}

// WatchLaterVerifyStatusDTO reports live progress of the dedicated paced
// background verification task ("逐个检查是否失效").
type WatchLaterVerifyStatusDTO struct {
	TaskID              string `json:"taskId,omitempty"`
	State               string `json:"state"`
	Site                string `json:"site,omitempty"`
	Checked             int    `json:"checked"`
	Total               int    `json:"total"`
	Pending             int    `json:"pending"`
	CurrentItemKey      string `json:"currentItemKey,omitempty"`
	CurrentTitle        string `json:"currentTitle,omitempty"`
	CurrentSite         string `json:"currentSite,omitempty"`
	RemovedFromAccount  int    `json:"removedFromAccount"`
	UpstreamDeleted     int    `json:"upstreamDeleted"`
	UpstreamUnavailable int    `json:"upstreamUnavailable"`
	PauseReason         string `json:"pauseReason,omitempty"`
	StartedAt           string `json:"startedAt,omitempty"`
	UpdatedAt           string `json:"updatedAt,omitempty"`
	FinishedAt          string `json:"finishedAt,omitempty"`
}

// WatchLaterProgressUpdate updates offline playback / reading resume position.
// AutoMarkDone is a deprecated optional field kept for backward compatibility
// and is ignored by the service.
type WatchLaterProgressUpdate struct {
	ResumeSec    *float64 `json:"resumeSec,omitempty"`
	ResumePart   *int     `json:"resumePart,omitempty"`
	ResumePage   *int     `json:"resumePage,omitempty"`
	DurationSec  *int     `json:"durationSec,omitempty"`
	AutoMarkDone *bool    `json:"autoMarkDone,omitempty"`
}

// WatchLaterStatePatch updates user-editable triage metadata on a Watch-Later item.
type WatchLaterStatePatch struct {
	TaskAction *string `json:"taskAction,omitempty"`
	InboxState *string `json:"inboxState,omitempty"`
	Pinned     *bool   `json:"pinned,omitempty"`
	Note       *string `json:"note,omitempty"`
}

// WatchLaterDeleteResult summarizes DeleteWatchLaterItems.
type WatchLaterDeleteResult struct {
	DeletedKeys    []string            `json:"deletedKeys,omitempty"`
	FreedBytes     int64               `json:"freedBytes,omitempty"`
	BlockedOrphans []WatchLaterItemDTO `json:"blockedOrphans,omitempty"`
}

// WatchLaterCleanBatchOptions configures batch cleanup ("清理已取消收藏").
type WatchLaterCleanBatchOptions struct {
	Mode           string `json:"mode"`
	Site           string `json:"site,omitempty"`
	IncludeOrphans bool   `json:"includeOrphans,omitempty"`
	DryRun         bool   `json:"dryRun,omitempty"`
}

// WatchLaterCleanBatchResult summarizes a dry-run or executed batch cleanup.
type WatchLaterCleanBatchResult struct {
	Mode               string   `json:"mode"`
	DryRun             bool     `json:"dryRun"`
	MatchedCount       int      `json:"matchedCount"`
	DeletedCount       int      `json:"deletedCount"`
	SkippedOrphanCount int      `json:"skippedOrphanCount"`
	ReclaimableBytes   int64    `json:"reclaimableBytes"`
	FreedBytes         int64    `json:"freedBytes"`
	DeletedKeys        []string `json:"deletedKeys,omitempty"`
}

// WatchLaterPromoteOptions configures zero-re-download atomic promotion into the main Media Library.
type WatchLaterPromoteOptions struct {
	// RemoveFromWatchLater marks promoted items as "promoted"
	// when nil or true; when explicitly false, keeps the inbox item as a todo with
	// cache_state="library_ref" pointing to the main Media Library.
	RemoveFromWatchLater *bool            `json:"removeFromWatchLater,omitempty"`
	ConflictMode         string           `json:"conflictMode,omitempty"` // "", "keep_local", "use_imported", "merge", "keep_both"
	Via                  *library.ItemVia `json:"via,omitempty"`
}

func (o WatchLaterPromoteOptions) shouldRemoveFromWatchLater() bool {
	if o.RemoveFromWatchLater == nil {
		return true
	}
	return *o.RemoveFromWatchLater
}

// WatchLaterPromoteItemResult describes one item's promotion outcome.
type WatchLaterPromoteItemResult struct {
	ItemKey    string `json:"itemKey"`
	Status     string `json:"status"` // "promoted", "merged", "already_in_library", "skipped", "failed"
	LibraryDir string `json:"libraryDir,omitempty"`
	HardLinked bool   `json:"hardLinked,omitempty"`
	Bytes      int64  `json:"bytes,omitempty"`
	Error      string `json:"error,omitempty"`
}

// WatchLaterPromoteResult aggregates outcomes across promoted Watch-Later items.
type WatchLaterPromoteResult struct {
	Promoted         int                           `json:"promoted"`
	Merged           int                           `json:"merged"`
	AlreadyInLibrary int                           `json:"alreadyInLibrary"`
	Skipped          int                           `json:"skipped"`
	Failed           int                           `json:"failed"`
	TotalBytes       int64                         `json:"totalBytes"`
	Items            []WatchLaterPromoteItemResult `json:"items,omitempty"`
}

// WatchLaterTaskEntry combines live Watch-Later download task telemetry with
// Watch-Later inbox item metadata for the dedicated caching progress view.
type WatchLaterTaskEntry struct {
	TaskID         string  `json:"taskId,omitempty"`
	ItemKey        string  `json:"itemKey"`
	Site           string  `json:"site"`
	Kind           string  `json:"kind,omitempty"`
	RawID          string  `json:"rawId,omitempty"`
	Title          string  `json:"title,omitempty"`
	PartTitle      string  `json:"partTitle,omitempty"`
	Page           int     `json:"page,omitempty"`
	AuthorUID      string  `json:"authorUid,omitempty"`
	AuthorName     string  `json:"authorName,omitempty"`
	AuthorUniqueID string  `json:"authorUniqueId,omitempty"`
	CoverPath      string  `json:"coverPath,omitempty"`
	URL            string  `json:"url,omitempty"`
	RescuedOffline bool    `json:"rescuedOffline,omitempty"`
	CacheState     string  `json:"cacheState,omitempty"`
	Source         string  `json:"source,omitempty"`
	Status         string  `json:"status"`
	Progress       float64 `json:"progress"`
	Bytes          int64   `json:"bytes"`
	TotalBytes     int64   `json:"totalBytes"`
	SpeedBps       int64   `json:"speedBps,omitempty"`
	PhaseHint      string  `json:"phaseHint,omitempty"`
	PauseReason    string  `json:"pauseReason,omitempty"`
	ErrorKind      string  `json:"errorKind,omitempty"`
	ErrorMessage   string  `json:"errorMessage,omitempty"`
	QualityHint    string  `json:"qualityHint,omitempty"`
	UpdatedAt      string  `json:"updatedAt,omitempty"`
}

// WatchLaterTasksSnapshot represents live Watch-Later caching progress, failures,
// and scheduler yield diagnostics.
type WatchLaterTasksSnapshot struct {
	Active        []WatchLaterTaskEntry `json:"active"`
	Failed        []WatchLaterTaskEntry `json:"failed"`
	SchedulerHint string                `json:"schedulerHint,omitempty"`
	ForceContinue bool                  `json:"forceContinue,omitempty"`
}

// WatchLaterService exposes the isolated desktop Watch-Later ("稍后再看") backend APIs.
type WatchLaterService interface {
	ListWatchLater(filter WatchLaterListFilter) (WatchLaterListResult, error)
	ListWatchLaterAuthors(siteID string) ([]WatchLaterAuthorDTO, error)
	GetWatchLaterItem(key string) (WatchLaterItemDTO, bool, error)
	WatchLaterMediaPath(key, relPath string) (string, error)
	WatchLaterStats() (WatchLaterStatsDTO, error)
	WatchLaterSyncStates() ([]WatchLaterSyncSiteState, error)
	ListWatchLaterTasks(ctx context.Context) (WatchLaterTasksSnapshot, error)
	GetWatchLaterTaskDetail(ctx context.Context, taskID string) (*download.Task, error)
	PauseWatchLaterTask(ctx context.Context, taskID string) error
	ResumeWatchLaterTask(ctx context.Context, taskID string) error
	CancelWatchLaterTask(ctx context.Context, taskID string) error
	RetryAllFailedWatchLater(ctx context.Context, siteID string) (int, error)
	SetWatchLaterForceContinue(on bool) error
	ResumeAllPausedWatchLater(ctx context.Context, siteID string) (int, error)
	SyncWatchLaterNow(ctx context.Context, siteID string, full bool) (WatchLaterSyncResult, error)
	StartWatchLaterVerify(ctx context.Context, siteID string, itemKeys []string) (WatchLaterVerifyStatusDTO, error)
	PauseWatchLaterVerify() (WatchLaterVerifyStatusDTO, error)
	ResumeWatchLaterVerify() (WatchLaterVerifyStatusDTO, error)
	CancelWatchLaterVerify() (WatchLaterVerifyStatusDTO, error)
	WatchLaterVerifyStatus() WatchLaterVerifyStatusDTO
	AddLinkToWatchLater(ctx context.Context, rawInput string) (WatchLaterItemDTO, error)
	UpdateWatchLaterProgress(key string, req WatchLaterProgressUpdate) (WatchLaterItemDTO, error)
	SetWatchLaterState(key string, patch WatchLaterStatePatch) (WatchLaterItemDTO, error)
	KeepWatchLaterDownload(ctx context.Context, itemKey string) error
	DismissWatchLaterVerify(taskID string) error
	RetryWatchLaterCache(ctx context.Context, keys []string) (int, error)
	DeleteWatchLaterItems(keys []string, allowDeleteOrphans bool) (WatchLaterDeleteResult, error)
	CleanWatchLaterBatch(opts WatchLaterCleanBatchOptions) (WatchLaterCleanBatchResult, error)
	PromoteWatchLaterItems(ctx context.Context, keys []string, opts WatchLaterPromoteOptions) (WatchLaterPromoteResult, error)
	PromoteWatchLaterByAuthor(ctx context.Context, siteID, authorUID string, opts WatchLaterPromoteOptions) (WatchLaterPromoteResult, error)
	CountWatchLaterByAuthor(siteID, authorUID string) (WatchLaterAuthorCountDTO, error)
}
