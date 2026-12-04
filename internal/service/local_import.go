package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/storage"
	"github.com/chialecode/trace/internal/subscription"
	"github.com/chialecode/trace/internal/transfer"
	_ "golang.org/x/image/webp"
)

// Local Bilibili import candidate statuses.
const (
	LocalImportStatusReady            = "ready"
	LocalImportStatusPendingAutoCache = "pending_auto_cache"
	LocalImportStatusAlreadyCached    = "already_cached"
	LocalImportStatusEmptyDir         = "empty_dir"
	LocalImportStatusError            = "error"
)

// Local Bilibili import directory layouts.
const (
	LocalImportLayoutMultiAuthor  = "multi_author"
	LocalImportLayoutSingleAuthor = "single_author"
	LocalImportLayoutSingleVideo  = "single_video"
)

// Local Bilibili author UID resolution sources.
const (
	LocalUIDSourceOverride       = "override"
	LocalUIDSourceSidecar        = "sidecar"
	LocalUIDSourceLibrarySibling = "library_sibling"
	LocalUIDSourceSubscription   = "subscription"
	LocalUIDSourceLibraryName    = "library_name"
	LocalUIDSourceSynthetic      = "synthetic"
	LocalUIDSourceUnknown        = "unknown"
)

// LocalImportUnsubscribedFilterKey is the subscription filter key for candidates
// that do not match any subscribed Bilibili account.
const LocalImportUnsubscribedFilterKey = "unsubscribed"

// LocalBilibiliScanOptions configures a read-only local Bilibili video directory scan.
type LocalBilibiliScanOptions struct {
	// AuthorUIDOverrides maps an exact folder author name to a positive numeric Bilibili UID.
	AuthorUIDOverrides map[string]string `json:"authorUidOverrides,omitempty"`
}

// LocalBilibiliImportOptions configures staging and importing selected candidates from a scan plan.
type LocalBilibiliImportOptions struct {
	// SelectedIDs lists candidate IDs to import. When nil, every candidate with
	// Status == LocalImportStatusReady is imported.
	SelectedIDs []string `json:"selectedIds,omitempty"`
	// AuthorUIDOverrides overrides resolved author UIDs by folder author name before staging.
	AuthorUIDOverrides map[string]string `json:"authorUidOverrides,omitempty"`
	// FrameExtractor optionally overrides Backend.frameExtractor for coverless videos.
	FrameExtractor func(ctx context.Context, videoPath, outJPEGPath string, atSec float64) error `json:"-"`
}

// LocalBilibiliSubtitle describes one discovered subtitle sidecar bound to a video part.
type LocalBilibiliSubtitle struct {
	SourcePath string `json:"sourcePath"`
	Ext        string `json:"ext"` // ".srt" or ".vtt"
	Language   string `json:"lan"`
	Name       string `json:"lanDoc"`
	AI         bool   `json:"ai,omitempty"`
}

// LocalBilibiliPart describes one parsed video part inside a local video folder.
type LocalBilibiliPart struct {
	Page           int                     `json:"page"`
	Title          string                  `json:"title"`
	SourcePath     string                  `json:"sourcePath"`
	IsSilentM4S    bool                    `json:"isSilentM4s,omitempty"`
	FileBytes      int64                   `json:"fileBytes"`
	SourceSHA256   string                  `json:"sourceSha256"`
	Width          int                     `json:"width,omitempty"`
	Height         int                     `json:"height,omitempty"`
	DurationSec    float64                 `json:"durationSec,omitempty"`
	Codecs         []string                `json:"codecs,omitempty"`
	Handlers       []string                `json:"handlers,omitempty"`
	NeedsFastStart bool                    `json:"needsFastStart,omitempty"`
	IsFragmented   bool                    `json:"isFragmented,omitempty"`
	Subtitles      []LocalBilibiliSubtitle `json:"subtitles,omitempty"`
	DanmakuPath    string                  `json:"danmakuPath,omitempty"`
}

// LocalBilibiliCandidate describes one discovered local video folder and its dry-run classification.
type LocalBilibiliCandidate struct {
	ID                string              `json:"id"`
	Status            string              `json:"status"` // LocalImportStatus*
	Selected          bool                `json:"selected"`
	SourceDir         string              `json:"sourceDir"`
	RelDir            string              `json:"relDir"`
	FolderAuthor      string              `json:"folderAuthor,omitempty"`
	AuthorUID         string              `json:"authorUid,omitempty"`
	AuthorMid         int64               `json:"authorMid,omitempty"`
	AuthorName        string              `json:"authorName,omitempty"`
	UIDSource         string              `json:"uidSource,omitempty"`
	SubscriptionID    string              `json:"subscriptionId,omitempty"`
	SubscriptionName  string              `json:"subscriptionName,omitempty"`
	RawID             string              `json:"rawId,omitempty"`
	ItemKey           string              `json:"itemKey,omitempty"`
	IDKind            string              `json:"idKind,omitempty"` // "bvid", "av_converted", "synthetic_hash"
	Title             string              `json:"title"`
	Desc              string              `json:"desc,omitempty"`
	PubTs             int64               `json:"pubTs,omitempty"`
	PubDate           string              `json:"pubDate,omitempty"`
	Duration          int                 `json:"duration,omitempty"`
	TotalBytes        int64               `json:"totalBytes,omitempty"`
	Parts             []LocalBilibiliPart `json:"parts,omitempty"`
	SilentM4S         bool                `json:"silentM4s,omitempty"`
	PendingAutoCache  bool                `json:"pendingAutoCache,omitempty"`
	PossibleDuplicate bool                `json:"possibleDuplicate,omitempty"`
	DuplicateHint     string              `json:"duplicateHint,omitempty"`
	NeedsFastStart    bool                `json:"needsFastStart,omitempty"`
	CoverSourcePath   string              `json:"coverSourcePath,omitempty"`
	CoverSHA256       string              `json:"coverSha256,omitempty"`
	CoverWidth        int                 `json:"coverWidth,omitempty"`
	CoverHeight       int                 `json:"coverHeight,omitempty"`
	NeedsFrameExtract bool                `json:"needsFrameExtract,omitempty"`
	SubtitleCount     int                 `json:"subtitleCount,omitempty"`
	DanmakuCount      int                 `json:"danmakuCount,omitempty"`
	MatchedLibraryKey string              `json:"matchedLibraryKey,omitempty"`
	Reason            string              `json:"reason,omitempty"`

	// sidecarMid holds an explicit positive numeric mid discovered in a local .nfo/.info.json sidecar.
	sidecarMid int64
}

// IsImportable reports whether the candidate has valid media parts and can be
// selected for import (either default-ready or manually toggled pending-auto-cache).
func (c LocalBilibiliCandidate) IsImportable() bool {
	if len(c.Parts) == 0 {
		return false
	}
	return c.Status == LocalImportStatusReady || c.Status == LocalImportStatusPendingAutoCache
}

// SubscriptionKey returns the canonical subscription filter key for this candidate:
// "sub:<id>" when linked to a subscription, or LocalImportUnsubscribedFilterKey otherwise.
func (c LocalBilibiliCandidate) SubscriptionKey() string {
	if c.SubscriptionID != "" {
		return "sub:" + c.SubscriptionID
	}
	return LocalImportUnsubscribedFilterKey
}

// LocalBilibiliAuthorSummary aggregates discovered candidates per folder author group.
type LocalBilibiliAuthorSummary struct {
	FolderName             string `json:"folderName"`
	ResolvedUID            string `json:"resolvedUid"`
	ResolvedMid            int64  `json:"resolvedMid,omitempty"`
	ResolvedName           string `json:"resolvedName"`
	UIDSource              string `json:"uidSource"`
	SubscriptionID         string `json:"subscriptionId,omitempty"`
	SubscriptionName       string `json:"subscriptionName,omitempty"`
	PendingAutoCache       bool   `json:"pendingAutoCache,omitempty"`
	PendingAutoCacheReason string `json:"pendingAutoCacheReason,omitempty"`
	ReadyCount             int    `json:"readyCount"`
	PendingAutoCacheCount  int    `json:"pendingAutoCacheCount,omitempty"`
	PossibleDuplicateCount int    `json:"possibleDuplicateCount,omitempty"`
	SilentM4SCount         int    `json:"silentM4sCount,omitempty"`
	AlreadyCachedCount     int    `json:"alreadyCachedCount"`
	EmptyDirCount          int    `json:"emptyDirCount"`
	ErrorCount             int    `json:"errorCount"`
	TotalBytes             int64  `json:"totalBytes"`
}

// SubscriptionKey returns the canonical subscription filter key for this author group.
func (a LocalBilibiliAuthorSummary) SubscriptionKey() string {
	if a.SubscriptionID != "" {
		return "sub:" + a.SubscriptionID
	}
	return LocalImportUnsubscribedFilterKey
}

// LocalBilibiliSubscriptionSummary aggregates discovered candidates by owning
// subscription (or into a single "unsubscribed" bucket when unsubscribed items exist).
type LocalBilibiliSubscriptionSummary struct {
	Key                    string `json:"key"`
	SubscriptionID         string `json:"subscriptionId,omitempty"`
	Name                   string `json:"name"`
	Unsubscribed           bool   `json:"unsubscribed,omitempty"`
	PendingAutoCache       bool   `json:"pendingAutoCache,omitempty"`
	AuthorCount            int    `json:"authorCount"`
	TotalCount             int    `json:"totalCount"`
	ReadyCount             int    `json:"readyCount"`
	PendingAutoCacheCount  int    `json:"pendingAutoCacheCount,omitempty"`
	PossibleDuplicateCount int    `json:"possibleDuplicateCount,omitempty"`
	SilentM4SCount         int    `json:"silentM4sCount,omitempty"`
	AlreadyCachedCount     int    `json:"alreadyCachedCount"`
	EmptyDirCount          int    `json:"emptyDirCount"`
	ErrorCount             int    `json:"errorCount"`
	TotalBytes             int64  `json:"totalBytes"`
}

// ImportableCount returns the total number of importable items (ready + pending_auto_cache)
// in this subscription group.
func (s LocalBilibiliSubscriptionSummary) ImportableCount() int {
	return s.ReadyCount + s.PendingAutoCacheCount
}

// LocalBilibiliScanPlan is the read-only dry-run preview produced by ScanLocalBilibiliVideos.
type LocalBilibiliScanPlan struct {
	Root                   string                             `json:"root"`
	Layout                 string                             `json:"layout"`
	ScannedAt              string                             `json:"scannedAt"`
	Candidates             []LocalBilibiliCandidate           `json:"candidates"`
	Authors                []LocalBilibiliAuthorSummary       `json:"authors,omitempty"`
	Subscriptions          []LocalBilibiliSubscriptionSummary `json:"subscriptions,omitempty"`
	ReadyCount             int                                `json:"readyCount"`
	PendingAutoCacheCount  int                                `json:"pendingAutoCacheCount,omitempty"`
	PossibleDuplicateCount int                                `json:"possibleDuplicateCount,omitempty"`
	SilentM4SCount         int                                `json:"silentM4sCount"`
	AlreadyCachedCount     int                                `json:"alreadyCachedCount"`
	EmptyDirCount          int                                `json:"emptyDirCount"`
	ErrorCount             int                                `json:"errorCount"`
	ReadyBytes             int64                              `json:"readyBytes"`
}

// LocalBilibiliScanSummary holds compact scan counts for TransferJob display.
type LocalBilibiliScanSummary struct {
	ReadyCount             int   `json:"readyCount"`
	PendingAutoCacheCount  int   `json:"pendingAutoCacheCount,omitempty"`
	PossibleDuplicateCount int   `json:"possibleDuplicateCount,omitempty"`
	SilentM4SCount         int   `json:"silentM4sCount,omitempty"`
	AlreadyCachedCount     int   `json:"alreadyCachedCount"`
	EmptyDirCount          int   `json:"emptyDirCount"`
	ErrorCount             int   `json:"errorCount,omitempty"`
	ReadyBytes             int64 `json:"readyBytes"`
}

// LocalBilibiliImportSummary reports the results of ApplyLocalBilibiliImport.
type LocalBilibiliImportSummary struct {
	Imported           int      `json:"imported"`
	Supplemented       int      `json:"supplemented"`
	Skipped            int      `json:"skipped"`
	SilentM4SConverted int      `json:"silentM4sConverted,omitempty"`
	FastStartRelocated int      `json:"fastStartRelocated,omitempty"`
	CoversExtracted    int      `json:"coversExtracted,omitempty"`
	SubtitlesConverted int      `json:"subtitlesConverted,omitempty"`
	Files              int      `json:"files"`
	Bytes              int64    `json:"bytes"`
	Errors             []string `json:"errors,omitempty"`
}

var (
	localImportShanghaiLoc = time.FixedZone("CST", 8*3600)
	localImportBiliLaunch  = time.Date(2009, 6, 26, 0, 0, 0, 0, localImportShanghaiLoc)

	reLocalDatePrefix  = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})(?:[\s_\-]+(.*))?$`)
	reLocalBV          = regexp.MustCompile(`(?i)(?:^|[^0-9A-Za-z])(BV1[1-9A-NP-Za-km-z]{9})(?:$|[^0-9A-Za-z])`)
	reLocalAV          = regexp.MustCompile(`(?i)(?:^|[^0-9A-Za-z])av([1-9][0-9]{0,18})(?:$|[^0-9A-Za-z])`)
	reLocalPageSpace   = regexp.MustCompile(`^(\d{1,3})\s+(.+)$`)
	reLocalPageDash    = regexp.MustCompile(`^(\d{1,3})-(.+)$`)
	reLocalPageP       = regexp.MustCompile(`^(?i)p(\d{1,3})(?:[\s_\-.]+(.*))?$`)
	reLocalPageOnly    = regexp.MustCompile(`^(\d{1,3})$`)
	reLocalCopySuffix  = regexp.MustCompile(`(?:\.\d+|\s*\(\d+\))$`)
	reLocalSafeLangChr = regexp.MustCompile(`[^A-Za-z0-9_-]`)
)

const (
	maxLocalImportDirs    = 50000
	maxLocalSidecarBytes  = 2 << 20
	localImportStreamBuf  = 256 * 1024
	localImportMaxSubSize = 16 << 20
)

type localMediaInspection struct {
	FileBytes      int64
	SHA256         string
	Width          int
	Height         int
	DurationSec    float64
	Handlers       []string
	Codecs         []string
	HasVideo       bool
	HasAudio       bool
	MoovBeforeMdat bool
	IsFragmented   bool
}

type localSidecarMeta struct {
	BVID   string
	AID    int64
	Mid    int64
	Author string
	Title  string
	Desc   string
	PubTs  int64
	PubDay string
}

type localVideoDirTarget struct {
	Dir          string
	FolderAuthor string
}

type localSubInfo struct {
	ID   string
	Name string
}

type existingLibraryIndex struct {
	byItemKey            map[string]library.ItemMetadata
	byVideoSHA           map[string]library.ItemMetadata
	byCoverSHA           map[string][]library.ItemMetadata
	byNormTitleDate      map[string][]library.ItemMetadata
	byMidDay             map[string][]library.ItemMetadata // "<mid>\x00<YYYY-MM-DD>" -> items owned by mid
	midsByAuthor         map[string]map[int64]string       // trimmed author_name -> mid -> canonical name
	nameByMid            map[int64]string
	subMidsByName        map[string]map[int64]string // subscriptions.json acc.Name -> mid -> acc.Name
	subByMid             map[int64]localSubInfo      // bilibili numeric mid -> owning subscription
	pendingAutoCacheMids map[int64]string            // mid -> reason when subscribed account awaits initial fullCache sweep
}

// ScanLocalBilibiliVideos performs a strictly read-only dry-run scan of a local
// directory containing Bilibili videos (multi-author root, single author folder,
// or single video folder) and resolves author UIDs and existing-library duplicates
// with zero network requests.
func (b *Backend) ScanLocalBilibiliVideos(
	ctx context.Context,
	root string,
	opts LocalBilibiliScanOptions,
	progress func(transfer.Progress),
) (LocalBilibiliScanPlan, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return LocalBilibiliScanPlan{}, err
	}
	root = strings.Trim(strings.TrimSpace(root), `"`)
	if root == "" {
		return LocalBilibiliScanPlan{}, errors.New("请填写要导入的本地视频文件夹")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return LocalBilibiliScanPlan{}, err
	}
	st, err := os.Lstat(absRoot)
	if err != nil || !st.IsDir() || library.IsLinkLike(st.Mode()) {
		return LocalBilibiliScanPlan{}, fmt.Errorf("不是有效的本地文件夹：%s", absRoot)
	}
	if err := library.RejectDirectoryLinks(absRoot); err != nil {
		return LocalBilibiliScanPlan{}, fmt.Errorf("目录含符号链接或目录联接：%w", err)
	}
	if progress == nil {
		progress = func(transfer.Progress) {}
	}

	layout, targets, err := discoverLocalVideoDirs(ctx, absRoot)
	if err != nil {
		return LocalBilibiliScanPlan{}, err
	}

	nowSH := time.Now().In(localImportShanghaiLoc)
	todayEnd := time.Date(nowSH.Year(), nowSH.Month(), nowSH.Day(), 23, 59, 59, 0, localImportShanghaiLoc)

	total := len(targets)
	candidates := make([]LocalBilibiliCandidate, 0, total)
	for i, target := range targets {
		if err := ctx.Err(); err != nil {
			return LocalBilibiliScanPlan{}, err
		}
		rel := localRelSlash(absRoot, target.Dir)
		progress(transfer.Progress{
			Phase:   "scan",
			Done:    i,
			Total:   total,
			Current: rel,
		})
		cand := scanOneLocalVideoDir(ctx, absRoot, target, todayEnd)
		candidates = append(candidates, cand)
	}

	plan, err := b.classifyLocalBilibiliCandidates(
		candidates,
		opts.AuthorUIDOverrides,
		absRoot,
		layout,
		time.Now().UTC().Format(time.RFC3339),
	)
	if err != nil {
		return LocalBilibiliScanPlan{}, err
	}

	progress(transfer.Progress{
		Phase: "scan",
		Done:  total,
		Total: total,
	})
	return plan, nil
}

// classifyLocalBilibiliCandidates runs the pure in-memory/index classification
// pass (dedup, sibling author voting, UID resolution, cross-folder overlap,
// fuzzy library duplicate warning, pending_auto_cache, and summary aggregation)
// with zero source-disk re-hashing and zero network requests.
func (b *Backend) classifyLocalBilibiliCandidates(
	rawCandidates []LocalBilibiliCandidate,
	rawAuthorOverrides map[string]string,
	root, layout, scannedAt string,
) (LocalBilibiliScanPlan, error) {
	idx, err := b.buildExistingBilibiliIndex()
	if err != nil {
		return LocalBilibiliScanPlan{}, err
	}

	plan := LocalBilibiliScanPlan{
		Root:      root,
		Layout:    layout,
		ScannedAt: scannedAt,
	}

	candidates := make([]LocalBilibiliCandidate, len(rawCandidates))
	for i, c := range rawCandidates {
		if len(c.Parts) > 0 {
			parts := make([]LocalBilibiliPart, len(c.Parts))
			for j, part := range c.Parts {
				if len(part.Codecs) > 0 {
					part.Codecs = append([]string(nil), part.Codecs...)
				}
				if len(part.Handlers) > 0 {
					part.Handlers = append([]string(nil), part.Handlers...)
				}
				if len(part.Subtitles) > 0 {
					part.Subtitles = append([]LocalBilibiliSubtitle(nil), part.Subtitles...)
				}
				parts[j] = part
			}
			c.Parts = parts
		}
		if len(c.Parts) > 0 && c.Status != LocalImportStatusEmptyDir && c.Status != LocalImportStatusError {
			c.Status = LocalImportStatusReady
			c.Selected = true
			c.PendingAutoCache = false
			c.PossibleDuplicate = false
			c.DuplicateHint = ""
			c.MatchedLibraryKey = ""
			c.AuthorUID = ""
			c.AuthorMid = 0
			c.AuthorName = ""
			c.UIDSource = ""
			c.SubscriptionID = ""
			c.SubscriptionName = ""
			if c.SilentM4S {
				c.Reason = "无音频流，将无损封装为静音 MP4"
			} else {
				c.Reason = ""
			}
		} else {
			c.AuthorUID = ""
			c.AuthorMid = 0
			c.AuthorName = ""
			c.UIDSource = ""
			c.SubscriptionID = ""
			c.SubscriptionName = ""
			c.PendingAutoCache = false
			c.PossibleDuplicate = false
			c.DuplicateHint = ""
		}
		candidates[i] = c
	}

	// Sort deterministically by FolderAuthor, RelDir before dedup/overlap checks.
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].FolderAuthor != candidates[j].FolderAuthor {
			return candidates[i].FolderAuthor < candidates[j].FolderAuthor
		}
		return candidates[i].RelDir < candidates[j].RelDir
	})

	// Count cover SHA-256 reuse across the entire scan so reused covers require title parity.
	coverScanCount := make(map[string]int, len(candidates))
	for i := range candidates {
		if c := candidates[i].CoverSHA256; c != "" {
			coverScanCount[c]++
		}
	}

	// Match candidates against existing TRACE library for deduplication & sibling author voting.
	siblingVotes := make(map[string]map[int64]bool) // folderAuthor -> set of matched numeric mids
	for i := range candidates {
		c := &candidates[i]
		if c.Status != LocalImportStatusReady {
			continue
		}
		// 1. Check strict already_cached deduplication.
		if matched, ok := matchExistingForDedup(*c, idx, coverScanCount); ok {
			c.Status = LocalImportStatusAlreadyCached
			c.Selected = false
			c.MatchedLibraryKey = matched.ItemKey
			c.Reason = "媒体库已存在相同视频"
			recordSiblingVote(siblingVotes, c.FolderAuthor, matched)
			continue
		}
		// 2. Even if not deduped, check broader sibling match (cover or exact normalized title+date+duration)
		// solely for author UID voting when the candidate belongs to a named author folder.
		if c.FolderAuthor != "" {
			if matched, ok := matchExistingForSiblingVote(*c, idx); ok {
				recordSiblingVote(siblingVotes, c.FolderAuthor, matched)
			}
		}
	}

	// Normalize overrides map.
	overrides := normalizeAuthorOverrides(rawAuthorOverrides)

	// Resolve author UID/Mid/Name for every candidate using the 5-level offline hierarchy,
	// then link any resolved positive Bilibili numeric mid to its owning subscription.
	for i := range candidates {
		c := &candidates[i]
		uid, mid, name, source := resolveLocalCandidateAuthor(*c, overrides, siblingVotes, idx)
		c.AuthorUID = uid
		c.AuthorMid = mid
		c.AuthorName = name
		c.UIDSource = source
		if mid > 0 {
			if subInfo, ok := idx.subByMid[mid]; ok {
				c.SubscriptionID = subInfo.ID
				c.SubscriptionName = subInfo.Name
			}
		}
	}

	// Deduplicate identical ItemKeys within the same scan (keep first ready candidate).
	seenItemKey := make(map[string]int, len(candidates))
	for i := range candidates {
		c := &candidates[i]
		if c.ItemKey == "" {
			continue
		}
		if c.Status != LocalImportStatusReady {
			continue
		}
		if prevIdx, exists := seenItemKey[c.ItemKey]; exists {
			c.Status = LocalImportStatusAlreadyCached
			c.Selected = false
			c.Reason = "与本次扫描的 " + candidates[prevIdx].RelDir + " 内容完全相同"
			continue
		}
		seenItemKey[c.ItemKey] = i
	}

	// Flag cross-folder part SHA-256 subset/partial overlaps within the same scan
	// (e.g., a 1P folder whose video matches P1 of a 2P folder in the same scan).
	markCrossFolderPartOverlaps(candidates)

	// Flag potential duplicates against already-cached items of the same author
	// when cover bytes differ or cover is missing (same author + date +-1d +
	// duration within 1.5s + high title similarity).
	for i := range candidates {
		c := &candidates[i]
		if c.Status != LocalImportStatusReady || c.PossibleDuplicate || c.AuthorMid <= 0 {
			continue
		}
		if matched, ok := matchExistingForPossibleDedup(*c, idx); ok {
			c.PossibleDuplicate = true
			c.Selected = false
			c.MatchedLibraryKey = matched.ItemKey
			matchLabel := firstNonEmpty(strings.TrimSpace(matched.Title), matched.RawID)
			if matched.RawID != "" && matched.RawID != matchLabel {
				matchLabel = fmt.Sprintf("%s（%s）", matchLabel, matched.RawID)
			}
			c.DuplicateHint = "疑似与媒体库已有视频重复：" + matchLabel + "，默认不勾选"
		}
	}

	// Mark candidates whose subscribed UP account has not yet completed its
	// initial fullCache sweep (or has an active videos cache queue) as
	// pending_auto_cache (default unselected, manually toggleable) so local
	// import does not duplicate videos TRACE is about to download natively.
	for i := range candidates {
		c := &candidates[i]
		if c.Status != LocalImportStatusReady || c.AuthorMid <= 0 {
			continue
		}
		if reason, pending := idx.pendingAutoCacheMids[c.AuthorMid]; pending {
			c.Status = LocalImportStatusPendingAutoCache
			c.Selected = false
			c.PendingAutoCache = true
			c.Reason = reason
		}
	}

	// Ensure unique stable candidate IDs and compute summary counts + author/subscription breakdown.
	usedIDs := make(map[string]bool, len(candidates))
	authorMap := make(map[string]*LocalBilibiliAuthorSummary)
	var authorOrder []string
	subMap := make(map[string]*LocalBilibiliSubscriptionSummary)
	subAuthors := make(map[string]map[string]bool)
	var subOrder []string

	for i := range candidates {
		c := &candidates[i]
		baseID := c.ItemKey
		if baseID == "" || usedIDs[baseID] {
			sum := sha256.Sum256([]byte(c.RelDir))
			baseID = "dir_" + hex.EncodeToString(sum[:6])
		}
		candID := baseID
		for seq := 2; usedIDs[candID]; seq++ {
			candID = fmt.Sprintf("%s#%d", baseID, seq)
		}
		usedIDs[candID] = true
		c.ID = candID

		switch c.Status {
		case LocalImportStatusReady:
			plan.ReadyCount++
			plan.ReadyBytes += c.TotalBytes
			if c.SilentM4S {
				plan.SilentM4SCount++
			}
			if c.PossibleDuplicate {
				plan.PossibleDuplicateCount++
			}
		case LocalImportStatusPendingAutoCache:
			plan.PendingAutoCacheCount++
			if c.SilentM4S {
				plan.SilentM4SCount++
			}
			if c.PossibleDuplicate {
				plan.PossibleDuplicateCount++
			}
		case LocalImportStatusAlreadyCached:
			plan.AlreadyCachedCount++
		case LocalImportStatusEmptyDir:
			plan.EmptyDirCount++
		case LocalImportStatusError:
			plan.ErrorCount++
		}

		groupKey := c.FolderAuthor + "\x00" + c.AuthorUID
		as, ok := authorMap[groupKey]
		if !ok {
			pendingReason := ""
			if c.AuthorMid > 0 {
				pendingReason = idx.pendingAutoCacheMids[c.AuthorMid]
			}
			as = &LocalBilibiliAuthorSummary{
				FolderName:             c.FolderAuthor,
				ResolvedUID:            c.AuthorUID,
				ResolvedMid:            c.AuthorMid,
				ResolvedName:           c.AuthorName,
				UIDSource:              c.UIDSource,
				SubscriptionID:         c.SubscriptionID,
				SubscriptionName:       c.SubscriptionName,
				PendingAutoCache:       pendingReason != "",
				PendingAutoCacheReason: pendingReason,
			}
			authorMap[groupKey] = as
			authorOrder = append(authorOrder, groupKey)
		}
		switch c.Status {
		case LocalImportStatusReady:
			as.ReadyCount++
			as.TotalBytes += c.TotalBytes
			if c.SilentM4S {
				as.SilentM4SCount++
			}
			if c.PossibleDuplicate {
				as.PossibleDuplicateCount++
			}
		case LocalImportStatusPendingAutoCache:
			as.PendingAutoCacheCount++
			as.TotalBytes += c.TotalBytes
			if c.SilentM4S {
				as.SilentM4SCount++
			}
			if c.PossibleDuplicate {
				as.PossibleDuplicateCount++
			}
		case LocalImportStatusAlreadyCached:
			as.AlreadyCachedCount++
		case LocalImportStatusEmptyDir:
			as.EmptyDirCount++
		case LocalImportStatusError:
			as.ErrorCount++
		}

		subKey := c.SubscriptionKey()
		ss, ok := subMap[subKey]
		if !ok {
			if c.SubscriptionID != "" {
				ss = &LocalBilibiliSubscriptionSummary{
					Key:            subKey,
					SubscriptionID: c.SubscriptionID,
					Name:           firstNonEmpty(c.SubscriptionName, c.AuthorName, c.SubscriptionID),
				}
			} else {
				ss = &LocalBilibiliSubscriptionSummary{
					Key:          LocalImportUnsubscribedFilterKey,
					Name:         "未订阅",
					Unsubscribed: true,
				}
			}
			subMap[subKey] = ss
			subAuthors[subKey] = make(map[string]bool)
			subOrder = append(subOrder, subKey)
		}
		ss.TotalCount++
		authorKey := firstNonEmpty(c.AuthorUID, groupKey)
		if !subAuthors[subKey][authorKey] {
			subAuthors[subKey][authorKey] = true
			ss.AuthorCount++
		}
		if c.PendingAutoCache || (c.AuthorMid > 0 && idx.pendingAutoCacheMids[c.AuthorMid] != "") {
			ss.PendingAutoCache = true
		}
		switch c.Status {
		case LocalImportStatusReady:
			ss.ReadyCount++
			ss.TotalBytes += c.TotalBytes
			if c.SilentM4S {
				ss.SilentM4SCount++
			}
			if c.PossibleDuplicate {
				ss.PossibleDuplicateCount++
			}
		case LocalImportStatusPendingAutoCache:
			ss.PendingAutoCacheCount++
			ss.TotalBytes += c.TotalBytes
			if c.SilentM4S {
				ss.SilentM4SCount++
			}
			if c.PossibleDuplicate {
				ss.PossibleDuplicateCount++
			}
		case LocalImportStatusAlreadyCached:
			ss.AlreadyCachedCount++
		case LocalImportStatusEmptyDir:
			ss.EmptyDirCount++
		case LocalImportStatusError:
			ss.ErrorCount++
		}
	}

	authors := make([]LocalBilibiliAuthorSummary, 0, len(authorOrder))
	for _, k := range authorOrder {
		authors = append(authors, *authorMap[k])
	}
	sort.SliceStable(authors, func(i, j int) bool {
		if authors[i].ReadyCount != authors[j].ReadyCount {
			return authors[i].ReadyCount > authors[j].ReadyCount
		}
		if authors[i].PendingAutoCacheCount != authors[j].PendingAutoCacheCount {
			return authors[i].PendingAutoCacheCount > authors[j].PendingAutoCacheCount
		}
		return authors[i].ResolvedName < authors[j].ResolvedName
	})

	subscriptions := make([]LocalBilibiliSubscriptionSummary, 0, len(subOrder))
	for _, k := range subOrder {
		subscriptions = append(subscriptions, *subMap[k])
	}
	sort.SliceStable(subscriptions, func(i, j int) bool {
		if subscriptions[i].Unsubscribed != subscriptions[j].Unsubscribed {
			return !subscriptions[i].Unsubscribed
		}
		impI := subscriptions[i].ImportableCount()
		impJ := subscriptions[j].ImportableCount()
		if impI != impJ {
			return impI > impJ
		}
		if subscriptions[i].TotalCount != subscriptions[j].TotalCount {
			return subscriptions[i].TotalCount > subscriptions[j].TotalCount
		}
		if subscriptions[i].Name != subscriptions[j].Name {
			return subscriptions[i].Name < subscriptions[j].Name
		}
		return subscriptions[i].Key < subscriptions[j].Key
	})

	plan.Candidates = candidates
	plan.Authors = authors
	plan.Subscriptions = subscriptions
	return plan, nil
}

// isLocalImportLibraryVideo mirrors library.FeedFilter{Kind: "video"} in memory
// without hitting the filesystem (matches Kind=="video" or non-GIF video Media/NotePages).
func isLocalImportLibraryVideo(it library.ItemMetadata) bool {
	if strings.EqualFold(strings.TrimSpace(it.Kind), "video") {
		return true
	}
	for _, m := range it.Media {
		if m.Role == "video" && !m.GIF {
			return true
		}
	}
	for _, p := range it.NotePages {
		if p.Kind == "video" && !p.GIF {
			return true
		}
	}
	return false
}

func (b *Backend) buildExistingBilibiliIndex() (*existingLibraryIndex, error) {
	idx := &existingLibraryIndex{
		byItemKey:            make(map[string]library.ItemMetadata),
		byVideoSHA:           make(map[string]library.ItemMetadata),
		byCoverSHA:           make(map[string][]library.ItemMetadata),
		byNormTitleDate:      make(map[string][]library.ItemMetadata),
		byMidDay:             make(map[string][]library.ItemMetadata),
		midsByAuthor:         make(map[string]map[int64]string),
		nameByMid:            make(map[int64]string),
		subMidsByName:        make(map[string]map[int64]string),
		subByMid:             make(map[int64]localSubInfo),
		pendingAutoCacheMids: make(map[int64]string),
	}

	cachedCountByMid := make(map[int64]int)
	if b.lib != nil {
		// Use ListItemsMetaOnlyBySite (single SQLite query, 0 disk os.Stat calls)
		// because buildExistingBilibiliIndex runs both during scans and on live
		// UI AuthorUIDOverrides reclassification.
		items, err := b.lib.ListItemsMetaOnlyBySite("bilibili")
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			if it.IsArchivedSnapshot() || !isLocalImportLibraryVideo(it) {
				continue
			}
			if it.ItemKey != "" {
				idx.byItemKey[it.ItemKey] = it
			}
			if it.Author.Mid > 0 {
				cachedCountByMid[it.Author.Mid]++
				name := strings.TrimSpace(it.Author.Name)
				if name != "" {
					if idx.nameByMid[it.Author.Mid] == "" {
						idx.nameByMid[it.Author.Mid] = name
					}
					if idx.midsByAuthor[name] == nil {
						idx.midsByAuthor[name] = make(map[int64]string)
					}
					idx.midsByAuthor[name][it.Author.Mid] = name
				}
			}
			for _, m := range it.Media {
				sha := strings.ToLower(strings.TrimSpace(m.SHA256))
				if sha == "" {
					continue
				}
				switch m.Role {
				case "video":
					if _, exists := idx.byVideoSHA[sha]; !exists {
						idx.byVideoSHA[sha] = it
					}
				case "cover":
					idx.byCoverSHA[sha] = append(idx.byCoverSHA[sha], it)
				}
			}
			if it.PubTs > 0 {
				dayKey := shanghaiDayKey(it.PubTs)
				if normT := normalizeLocalImportTitle(it.Title); normT != "" {
					k := normT + "\x00" + dayKey
					idx.byNormTitleDate[k] = append(idx.byNormTitleDate[k], it)
				}
				if it.Author.Mid > 0 {
					mk := strconv.FormatInt(it.Author.Mid, 10) + "\x00" + dayKey
					idx.byMidDay[mk] = append(idx.byMidDay[mk], it)
				}
				if it.Via != nil && it.Via.UID != "" {
					if viaMid, err := strconv.ParseInt(strings.TrimSpace(it.Via.UID), 10, 64); err == nil && viaMid > 0 && viaMid != it.Author.Mid {
						mk := strconv.FormatInt(viaMid, 10) + "\x00" + dayKey
						idx.byMidDay[mk] = append(idx.byMidDay[mk], it)
					}
				}
			}
		}
	}

	activeVideoQueueMids := make(map[int64]bool)
	if b.queue != nil {
		for _, qt := range b.ListCacheQueue() {
			if strings.EqualFold(strings.TrimSpace(qt.Site), string(site.Bilibili)) &&
				strings.EqualFold(strings.TrimSpace(qt.List), "videos") &&
				isUnfinishedQueueStatus(qt.Status) {
				if mid, err := strconv.ParseInt(strings.TrimSpace(qt.User), 10, 64); err == nil && mid > 0 {
					activeVideoQueueMids[mid] = true
				}
			}
		}
	}

	if b.subs != nil {
		accountWorks, _ := b.subs.ListAccountWorks()
		now := time.Now()
		todaySH := shanghaiDayKey(now.Unix())
		if subs, err := b.subs.List(); err == nil {
			for _, sub := range subs {
				hasFullCache := sub.Rules.FullCache || slices.Contains(sub.Tags, subscription.TagFullCache)
				subID := strings.TrimSpace(sub.ID)
				subName := strings.TrimSpace(sub.Name)
				for _, acc := range sub.Accounts {
					if !strings.EqualFold(strings.TrimSpace(acc.Site), string(site.Bilibili)) {
						continue
					}
					mid, err := strconv.ParseInt(strings.TrimSpace(acc.UID), 10, 64)
					if err != nil || mid <= 0 {
						continue
					}
					name := strings.TrimSpace(acc.Name)
					if subID != "" {
						if _, exists := idx.subByMid[mid]; !exists {
							idx.subByMid[mid] = localSubInfo{
								ID:   subID,
								Name: firstNonEmpty(subName, name, strconv.FormatInt(mid, 10)),
							}
						}
					}
					if name != "" {
						idx.nameByMid[mid] = name
						if idx.subMidsByName[name] == nil {
							idx.subMidsByName[name] = make(map[int64]string)
						}
						idx.subMidsByName[name][mid] = name
					}
					if reason := pendingAutoCacheReasonForAccount(mid, acc, sub, hasFullCache, accountWorks, activeVideoQueueMids, cachedCountByMid[mid], now, todaySH); reason != "" {
						idx.pendingAutoCacheMids[mid] = reason
					}
				}
			}
		}
	}

	return idx, nil
}

func pendingAutoCacheReasonForAccount(
	mid int64,
	acc subscription.AccountRef,
	sub subscription.Subscription,
	hasFullCache bool,
	accountWorks map[string]subscription.AccountWorks,
	activeVideoQueueMids map[int64]bool,
	cachedCount int,
	now time.Time,
	todaySH string,
) string {
	if activeVideoQueueMids[mid] {
		return "待自动缓存（默认不勾选，该账号正在执行全部缓存队列，等待 TRACE 自动下载）"
	}
	if !hasFullCache {
		return ""
	}
	key := "bilibili:" + strconv.FormatInt(mid, 10)
	w, hasWorks := accountWorks[key]
	if !hasWorks || strings.TrimSpace(w.FullCacheAt) == "" {
		return "待自动缓存（默认不勾选，尚未完成首次全部缓存扫描，等待 TRACE 自动下载）"
	}
	addedStr := strings.TrimSpace(acc.AddedAt)
	if addedStr == "" {
		addedStr = strings.TrimSpace(sub.CreatedAt)
	}
	if addedAt, err := time.Parse(time.RFC3339, addedStr); err == nil {
		if now.Sub(addedAt) < 24*time.Hour && shanghaiDayKey(addedAt.Unix()) == todaySH && w.Total < 0 && cachedCount == 0 {
			return "待自动缓存（默认不勾选，今天新加入订阅且尚未完成首次全部缓存，等待 TRACE 自动下载）"
		}
	}
	return ""
}

func discoverLocalVideoDirs(ctx context.Context, root string) (string, []localVideoDirTarget, error) {
	if dirHasDirectMedia(root) {
		return LocalImportLayoutSingleVideo, []localVideoDirTarget{{Dir: root, FolderAuthor: ""}}, nil
	}

	d1Dirs, err := listDirectRealSubdirs(root)
	if err != nil {
		return "", nil, err
	}
	if len(d1Dirs) == 0 {
		return LocalImportLayoutSingleVideo, nil, nil
	}

	var (
		d1WithMedia int
		d2WithMedia int
		d2Total     int
		d2Map       = make(map[string][]string, len(d1Dirs))
	)
	for _, d1 := range d1Dirs {
		if err := ctx.Err(); err != nil {
			return "", nil, err
		}
		if dirHasDirectMedia(d1) {
			d1WithMedia++
		}
		subs, err := listDirectRealSubdirs(d1)
		if err != nil {
			continue
		}
		d2Map[d1] = subs
		d2Total += len(subs)
		for _, d2 := range subs {
			if dirHasDirectMedia(d2) {
				d2WithMedia++
			}
		}
	}

	var targets []localVideoDirTarget
	addTarget := func(dir, author string) error {
		if len(targets) >= maxLocalImportDirs {
			return fmt.Errorf("本地视频目录数量超过上限（%d），请分批导入", maxLocalImportDirs)
		}
		targets = append(targets, localVideoDirTarget{Dir: dir, FolderAuthor: author})
		return nil
	}

	switch {
	case d2WithMedia > 0:
		for _, d1 := range d1Dirs {
			if err := ctx.Err(); err != nil {
				return "", nil, err
			}
			authorName := strings.TrimSpace(filepath.Base(d1))
			subs := d2Map[d1]
			if len(subs) == 0 {
				if dirHasDirectMedia(d1) {
					if err := addTarget(d1, ""); err != nil {
						return "", nil, err
					}
				} else {
					if err := addTarget(d1, authorName); err != nil {
						return "", nil, err
					}
				}
				continue
			}
			if dirHasDirectMedia(d1) {
				if err := addTarget(d1, authorName); err != nil {
					return "", nil, err
				}
			}
			for _, d2 := range subs {
				if err := ctx.Err(); err != nil {
					return "", nil, err
				}
				if dirHasDirectMedia(d2) {
					if err := addTarget(d2, authorName); err != nil {
						return "", nil, err
					}
					continue
				}
				deeper := findDeepMediaDirs(ctx, d2)
				if len(deeper) > 0 {
					for _, dd := range deeper {
						if err := addTarget(dd, authorName); err != nil {
							return "", nil, err
						}
					}
				} else {
					if err := addTarget(d2, authorName); err != nil {
						return "", nil, err
					}
				}
			}
		}
		return LocalImportLayoutMultiAuthor, targets, nil

	case d1WithMedia > 0:
		authorName := strings.TrimSpace(filepath.Base(root))
		for _, d1 := range d1Dirs {
			if err := ctx.Err(); err != nil {
				return "", nil, err
			}
			if dirHasDirectMedia(d1) {
				if err := addTarget(d1, authorName); err != nil {
					return "", nil, err
				}
				continue
			}
			deeper := findDeepMediaDirs(ctx, d1)
			if len(deeper) > 0 {
				for _, dd := range deeper {
					if err := addTarget(dd, authorName); err != nil {
						return "", nil, err
					}
				}
			} else {
				if err := addTarget(d1, authorName); err != nil {
					return "", nil, err
				}
			}
		}
		return LocalImportLayoutSingleAuthor, targets, nil

	default:
		// Check deeper trees before treating leaf directories as empty_dir.
		for _, d1 := range d1Dirs {
			if err := ctx.Err(); err != nil {
				return "", nil, err
			}
			authorName := strings.TrimSpace(filepath.Base(d1))
			deeper := findDeepMediaDirs(ctx, d1)
			for _, dd := range deeper {
				if err := addTarget(dd, authorName); err != nil {
					return "", nil, err
				}
			}
		}
		if len(targets) > 0 {
			return LocalImportLayoutMultiAuthor, targets, nil
		}
		if d2Total > 0 {
			for _, d1 := range d1Dirs {
				authorName := strings.TrimSpace(filepath.Base(d1))
				for _, d2 := range d2Map[d1] {
					if err := addTarget(d2, authorName); err != nil {
						return "", nil, err
					}
				}
			}
			return LocalImportLayoutMultiAuthor, targets, nil
		}
		authorName := strings.TrimSpace(filepath.Base(root))
		for _, d1 := range d1Dirs {
			if err := addTarget(d1, authorName); err != nil {
				return "", nil, err
			}
		}
		return LocalImportLayoutSingleAuthor, targets, nil
	}
}

func listDirectRealSubdirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if library.IsLinkLike(entry.Type()) || !entry.IsDir() {
			continue
		}
		full := filepath.Join(dir, name)
		st, err := os.Lstat(full)
		if err != nil || !st.IsDir() || library.IsLinkLike(st.Mode()) {
			continue
		}
		out = append(out, full)
	}
	sort.Strings(out)
	return out, nil
}

func dirHasDirectMedia(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || library.IsLinkLike(entry.Type()) {
			continue
		}
		name := entry.Name()
		if isIgnoredLocalFileName(name) {
			continue
		}
		ext := strings.ToLower(filepath.Ext(name))
		if ext != ".mp4" && ext != ".m4s" {
			continue
		}
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !info.Mode().IsRegular() || library.IsLinkLike(info.Mode()) || info.Size() <= 0 {
			continue
		}
		return true
	}
	return false
}

func findDeepMediaDirs(ctx context.Context, start string) []string {
	seen := make(map[string]bool)
	var out []string
	_ = filepath.WalkDir(start, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if library.IsLinkLike(d.Type()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if p != start && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if isIgnoredLocalFileName(name) {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(name))
		if ext != ".mp4" && ext != ".m4s" {
			return nil
		}
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() || library.IsLinkLike(info.Mode()) || info.Size() <= 0 {
			return nil
		}
		dir := filepath.Dir(p)
		if !seen[dir] {
			seen[dir] = true
			out = append(out, dir)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func isIgnoredLocalFileName(name string) bool {
	return name == "" || strings.HasPrefix(name, ".") || storage.IsTempName(name)
}

func scanOneLocalVideoDir(
	ctx context.Context,
	root string,
	target localVideoDirTarget,
	todayEnd time.Time,
) LocalBilibiliCandidate {
	baseName := strings.TrimSpace(filepath.Base(target.Dir))
	pubTs, pubDate, cleanTitle := parseLocalDateAndTitle(baseName, todayEnd)
	if cleanTitle == "" {
		cleanTitle = baseName
	}

	cand := LocalBilibiliCandidate{
		SourceDir:    target.Dir,
		RelDir:       localRelSlash(root, target.Dir),
		FolderAuthor: target.FolderAuthor,
		Title:        cleanTitle,
		PubTs:        pubTs,
		PubDate:      pubDate,
	}

	if err := library.RejectDirectoryLinks(target.Dir); err != nil {
		cand.Status = LocalImportStatusError
		cand.Reason = "目录含符号链接或目录联接"
		return cand
	}

	entries, err := os.ReadDir(target.Dir)
	if err != nil {
		cand.Status = LocalImportStatusError
		cand.Reason = "无法读取目录：" + err.Error()
		return cand
	}

	var (
		mp4Paths      []string
		m4sPaths      []string
		imagePaths    []string
		subPaths      []string
		xmlPaths      []string
		sidecarPaths  []string
		hasAnyNonZero bool
	)

	for _, entry := range entries {
		if entry.IsDir() || library.IsLinkLike(entry.Type()) {
			continue
		}
		name := entry.Name()
		if isIgnoredLocalFileName(name) {
			continue
		}
		full := filepath.Join(target.Dir, name)
		info, err := os.Lstat(full)
		if err != nil || !info.Mode().IsRegular() || library.IsLinkLike(info.Mode()) {
			continue
		}
		if info.Size() > 0 {
			hasAnyNonZero = true
		}
		ext := strings.ToLower(filepath.Ext(name))
		switch ext {
		case ".mp4":
			if info.Size() > 0 {
				mp4Paths = append(mp4Paths, full)
			}
		case ".m4s":
			if info.Size() > 0 {
				m4sPaths = append(m4sPaths, full)
			}
		case ".jpg", ".jpeg", ".png", ".webp":
			if info.Size() > 0 {
				imagePaths = append(imagePaths, full)
			}
		case ".srt", ".vtt":
			if info.Size() > 0 && info.Size() <= localImportMaxSubSize {
				subPaths = append(subPaths, full)
			}
		case ".xml":
			if info.Size() > 0 && info.Size() <= localImportMaxSubSize {
				xmlPaths = append(xmlPaths, full)
			}
		case ".nfo", ".json":
			if info.Size() > 0 && info.Size() <= maxLocalSidecarBytes {
				sidecarPaths = append(sidecarPaths, full)
			}
		}
	}

	sort.Strings(mp4Paths)
	sort.Strings(m4sPaths)
	sort.Strings(imagePaths)
	sort.Strings(subPaths)
	sort.Strings(xmlPaths)
	sort.Strings(sidecarPaths)

	if len(mp4Paths) == 0 && len(m4sPaths) == 0 {
		cand.Status = LocalImportStatusEmptyDir
		if !hasAnyNonZero {
			cand.Reason = "空目录"
		} else {
			cand.Reason = "目录内没有有效的视频文件"
		}
		return cand
	}

	// Parse optional .nfo / .info.json sidecars (best-effort; never fatal).
	sidecar := parseLocalSidecars(sidecarPaths, todayEnd)
	if sidecar.Title != "" && (cand.Title == "" || cand.Title == baseName) {
		cand.Title = sidecar.Title
	}
	if sidecar.Desc != "" {
		cand.Desc = sidecar.Desc
	}
	if sidecar.PubTs > 0 {
		cand.PubTs = sidecar.PubTs
		if sidecar.PubDay != "" {
			cand.PubDate = sidecar.PubDay
		}
	}
	if sidecar.Mid > 0 {
		cand.sidecarMid = sidecar.Mid
	}
	if cand.FolderAuthor == "" && sidecar.Author != "" {
		cand.FolderAuthor = sidecar.Author
	}

	// When at least one muxed .mp4 exists, ignore leftover .m4s segments in the same folder.
	useM4S := len(mp4Paths) == 0
	mediaPaths := mp4Paths
	if useM4S {
		mediaPaths = m4sPaths
	}

	type rawMediaItem struct {
		path      string
		insp      localMediaInspection
		silentM4S bool
		parsedPg  int
		hasPage   bool
		partTitle string
	}

	var inspected []rawMediaItem
	var firstInspectErr error
	for _, mp := range mediaPaths {
		if ctx.Err() != nil {
			cand.Status = LocalImportStatusError
			cand.Reason = "扫描已取消"
			return cand
		}
		insp, err := inspectLocalMediaFile(ctx, mp)
		if err != nil {
			if firstInspectErr == nil {
				firstInspectErr = err
			}
			continue
		}
		if !insp.HasVideo {
			// Skip audio-only .m4s segments; if no video track exists at all, report below.
			if firstInspectErr == nil {
				firstInspectErr = errors.New("媒体文件缺少有效视频轨")
			}
			continue
		}
		if insp.DurationSec <= 0 {
			if firstInspectErr == nil {
				firstInspectErr = errors.New("媒体文件时长无效")
			}
			continue
		}
		pg, hasPg, pt := parseLocalPartName(filepath.Base(mp), cand.Title, todayEnd)
		inspected = append(inspected, rawMediaItem{
			path:      mp,
			insp:      insp,
			silentM4S: useM4S && !insp.HasAudio,
			parsedPg:  pg,
			hasPage:   hasPg,
			partTitle: pt,
		})
	}

	if len(inspected) == 0 {
		cand.Status = LocalImportStatusError
		if firstInspectErr != nil {
			cand.Reason = firstInspectErr.Error()
		} else {
			cand.Reason = "未找到有效的视频流"
		}
		return cand
	}

	// Deduplicate byte-identical media files inside the same folder (keep cleanest filename).
	dedupBySHA := make(map[string]rawMediaItem, len(inspected))
	var dedupOrder []string
	for _, item := range inspected {
		prev, exists := dedupBySHA[item.insp.SHA256]
		if !exists {
			dedupBySHA[item.insp.SHA256] = item
			dedupOrder = append(dedupOrder, item.insp.SHA256)
			continue
		}
		if preferLocalMediaCandidate(item.path, item.hasPage, prev.path, prev.hasPage) {
			dedupBySHA[item.insp.SHA256] = item
		}
	}

	uniqueMedia := make([]rawMediaItem, 0, len(dedupOrder))
	for _, sha := range dedupOrder {
		uniqueMedia = append(uniqueMedia, dedupBySHA[sha])
	}

	// Assign page numbers preserving explicit non-consecutive numbers (e.g. [1, 3]).
	usedPages := make(map[int]bool, len(uniqueMedia))
	maxPage := 0
	for i := range uniqueMedia {
		if uniqueMedia[i].hasPage && uniqueMedia[i].parsedPg > 0 && !usedPages[uniqueMedia[i].parsedPg] {
			usedPages[uniqueMedia[i].parsedPg] = true
			if uniqueMedia[i].parsedPg > maxPage {
				maxPage = uniqueMedia[i].parsedPg
			}
		} else {
			uniqueMedia[i].hasPage = false
		}
	}
	nextUnusedPage := func() int {
		for p := 1; ; p++ {
			if !usedPages[p] {
				usedPages[p] = true
				if p > maxPage {
					maxPage = p
				}
				return p
			}
		}
	}
	for i := range uniqueMedia {
		if !uniqueMedia[i].hasPage {
			uniqueMedia[i].parsedPg = nextUnusedPage()
		}
	}

	sort.SliceStable(uniqueMedia, func(i, j int) bool {
		if uniqueMedia[i].parsedPg != uniqueMedia[j].parsedPg {
			return uniqueMedia[i].parsedPg < uniqueMedia[j].parsedPg
		}
		return filepath.Base(uniqueMedia[i].path) < filepath.Base(uniqueMedia[j].path)
	})

	// If single-part and folder lacked a date prefix, check video filename stem for YYYY-MM-DD.
	if cand.PubTs == 0 && len(uniqueMedia) == 1 {
		stem := strings.TrimSuffix(filepath.Base(uniqueMedia[0].path), filepath.Ext(uniqueMedia[0].path))
		if ts, day, stripped := parseLocalDateAndTitle(stem, todayEnd); ts > 0 {
			cand.PubTs = ts
			cand.PubDate = day
			if cand.Title == baseName && stripped != "" {
				cand.Title = stripped
			}
		}
	}

	var (
		parts      = make([]LocalBilibiliPart, 0, len(uniqueMedia))
		partSHAs   = make([]string, 0, len(uniqueMedia))
		totalDur   float64
		totalBytes int64
	)
	for _, item := range uniqueMedia {
		needsFastStart := !item.silentM4S && !item.insp.MoovBeforeMdat
		part := LocalBilibiliPart{
			Page:           item.parsedPg,
			Title:          firstNonEmpty(item.partTitle, cand.Title, fmt.Sprintf("P%d", item.parsedPg)),
			SourcePath:     item.path,
			IsSilentM4S:    item.silentM4S,
			FileBytes:      item.insp.FileBytes,
			SourceSHA256:   item.insp.SHA256,
			Width:          item.insp.Width,
			Height:         item.insp.Height,
			DurationSec:    item.insp.DurationSec,
			Codecs:         item.insp.Codecs,
			Handlers:       item.insp.Handlers,
			NeedsFastStart: needsFastStart,
			IsFragmented:   item.insp.IsFragmented,
		}
		if part.IsSilentM4S {
			cand.SilentM4S = true
		}
		if part.NeedsFastStart {
			cand.NeedsFastStart = true
		}
		totalDur += item.insp.DurationSec
		totalBytes += item.insp.FileBytes
		partSHAs = append(partSHAs, item.insp.SHA256)
		parts = append(parts, part)
	}

	// Pair subtitles and danmaku sidecars to parts.
	pairLocalSubtitles(parts, subPaths)
	pairLocalDanmaku(parts, xmlPaths)
	for i := range parts {
		cand.SubtitleCount += len(parts[i].Subtitles)
		if parts[i].DanmakuPath != "" {
			cand.DanmakuCount++
		}
	}

	// Select cover strictly preferring exact stem match to main video before other images.
	coverPath, coverSHA, coverW, coverH, coverBytes := selectLocalCover(ctx, parts, imagePaths, baseName, cand.Title)
	if coverPath != "" {
		cand.CoverSourcePath = coverPath
		cand.CoverSHA256 = coverSHA
		cand.CoverWidth = coverW
		cand.CoverHeight = coverH
		totalBytes += coverBytes
	} else {
		cand.NeedsFrameExtract = true
	}

	// Resolve optional real BV / AV ID or deterministic content-addressed legacy_<12hex>.
	rawID, idKind := resolveLocalVideoID(baseName, parts, sidecar)
	if rawID == "" {
		sum := sha256.Sum256([]byte(strings.Join(partSHAs, ":")))
		rawID = "legacy_" + hex.EncodeToString(sum[:6])
		idKind = "synthetic_hash"
	}

	cand.Parts = parts
	cand.RawID = rawID
	cand.IDKind = idKind
	cand.ItemKey = library.CanonicalItemKey("bilibili", "video", rawID)
	cand.Duration = int(math.Round(totalDur))
	cand.TotalBytes = totalBytes
	cand.Status = LocalImportStatusReady
	cand.Selected = true
	if cand.SilentM4S {
		cand.Reason = "无音频流，将无损封装为静音 MP4"
	}
	return cand
}

func preferLocalMediaCandidate(aPath string, aHasPage bool, bPath string, bHasPage bool) bool {
	if aHasPage != bHasPage {
		return aHasPage
	}
	aStem := strings.TrimSuffix(filepath.Base(aPath), filepath.Ext(aPath))
	bStem := strings.TrimSuffix(filepath.Base(bPath), filepath.Ext(bPath))
	aCopy := reLocalCopySuffix.MatchString(aStem)
	bCopy := reLocalCopySuffix.MatchString(bStem)
	if aCopy != bCopy {
		return !aCopy
	}
	if len(aStem) != len(bStem) {
		return len(aStem) < len(bStem)
	}
	return aPath < bPath
}

func parseLocalDateAndTitle(name string, todayEnd time.Time) (int64, string, string) {
	trimmed := strings.TrimSpace(name)
	m := reLocalDatePrefix.FindStringSubmatch(trimmed)
	if len(m) != 5 {
		return 0, "", trimmed
	}
	dateStr := m[1] + "-" + m[2] + "-" + m[3]
	parsed, err := time.ParseInLocation("2006-01-02", dateStr, localImportShanghaiLoc)
	if err != nil {
		return 0, "", trimmed
	}
	if parsed.Before(localImportBiliLaunch) || parsed.After(todayEnd) {
		return 0, "", trimmed
	}
	noon := time.Date(parsed.Year(), parsed.Month(), parsed.Day(), 12, 0, 0, 0, localImportShanghaiLoc)
	title := strings.TrimSpace(m[4])
	return noon.Unix(), dateStr, title
}

func parseLocalPartName(fileName, fallbackTitle string, todayEnd time.Time) (page int, hasPage bool, title string) {
	stem := strings.TrimSpace(strings.TrimSuffix(fileName, filepath.Ext(fileName)))
	if stem == "" {
		return 0, false, fallbackTitle
	}
	// Strip leading YYYY-MM-DD date prefix so a 4-digit year is never parsed as a page number.
	if ts, _, rest := parseLocalDateAndTitle(stem, todayEnd); ts > 0 && rest != "" {
		stem = rest
	}
	if m := reLocalPageSpace.FindStringSubmatch(stem); len(m) == 3 {
		if p, err := strconv.Atoi(m[1]); err == nil && p > 0 {
			return p, true, strings.TrimSpace(m[2])
		}
	}
	if m := reLocalPageDash.FindStringSubmatch(stem); len(m) == 3 {
		if p, err := strconv.Atoi(m[1]); err == nil && p > 0 {
			return p, true, strings.TrimSpace(m[2])
		}
	}
	if m := reLocalPageP.FindStringSubmatch(stem); len(m) == 3 {
		if p, err := strconv.Atoi(m[1]); err == nil && p > 0 {
			t := strings.TrimSpace(m[2])
			if t == "" {
				t = fallbackTitle
			}
			return p, true, t
		}
	}
	if m := reLocalPageOnly.FindStringSubmatch(stem); len(m) == 2 {
		if p, err := strconv.Atoi(m[1]); err == nil && p > 0 {
			return p, true, fallbackTitle
		}
	}
	return 0, false, stem
}

func resolveLocalVideoID(folderName string, parts []LocalBilibiliPart, sidecar localSidecarMeta) (string, string) {
	if sidecar.BVID != "" {
		if norm, ok := validBVID(sidecar.BVID); ok {
			return norm, "bvid"
		}
	}
	if sidecar.AID > 0 {
		if bv := bilibili.AvToBv(sidecar.AID); bv != "" {
			return bv, "av_converted"
		}
	}
	searchTexts := make([]string, 0, 1+len(parts))
	searchTexts = append(searchTexts, folderName)
	for _, p := range parts {
		searchTexts = append(searchTexts, filepath.Base(p.SourcePath))
	}
	for _, text := range searchTexts {
		if m := reLocalBV.FindStringSubmatch(text); len(m) == 2 {
			if norm, ok := validBVID(m[1]); ok {
				return norm, "bvid"
			}
		}
	}
	for _, text := range searchTexts {
		if m := reLocalAV.FindStringSubmatch(text); len(m) == 2 {
			if aid, err := strconv.ParseInt(m[1], 10, 64); err == nil && aid > 0 {
				if bv := bilibili.AvToBv(aid); bv != "" {
					return bv, "av_converted"
				}
			}
		}
	}
	return "", ""
}

func validBVID(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) != 12 || !strings.EqualFold(raw[:3], "BV1") {
		return "", false
	}
	norm := "BV1" + raw[3:]
	if _, ok := bilibili.BvToAv(norm); !ok {
		return "", false
	}
	return norm, true
}

func inspectLocalMediaFile(ctx context.Context, path string) (localMediaInspection, error) {
	f, err := os.Open(path)
	if err != nil {
		return localMediaInspection{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return localMediaInspection{}, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return localMediaInspection{}, errors.New("媒体文件为空或不是普通文件")
	}

	h := sha256.New()
	buf := make([]byte, localImportStreamBuf)
	for {
		if err := ctx.Err(); err != nil {
			return localMediaInspection{}, err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return localMediaInspection{}, rerr
		}
	}
	shaHex := hex.EncodeToString(h.Sum(nil))

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return localMediaInspection{}, err
	}
	parsed, err := mp4.DecodeFile(localCtxReadSeeker{File: f, ctx: ctx}, mp4.WithDecodeMode(mp4.DecModeLazyMdat), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil || parsed == nil {
		return localMediaInspection{}, errors.New("解析媒体容器失败")
	}

	var declared uint64
	moovIdx, mdatIdx := -1, -1
	hasMoof := false
	for idx, ch := range parsed.Children {
		declared += ch.Size()
		switch ch.Type() {
		case "pssh":
			return localMediaInspection{}, errors.New("不支持加密的 MP4 媒体")
		case "moov":
			if moovIdx == -1 {
				moovIdx = idx
			}
		case "mdat":
			if mdatIdx == -1 {
				mdatIdx = idx
			}
		case "moof":
			hasMoof = true
		}
	}
	if declared != uint64(info.Size()) {
		return localMediaInspection{}, errors.New("媒体容器 box 总长度与文件大小不一致")
	}

	moov := parsed.Moov
	if moov == nil && parsed.Init != nil {
		moov = parsed.Init.Moov
	}
	if moov == nil {
		return localMediaInspection{}, errors.New("媒体容器缺少 moov 头部")
	}
	if err := checkLocalMoovNotEncrypted(parsed, moov); err != nil {
		return localMediaInspection{}, err
	}

	isFragmented := parsed.IsFragmented() || hasMoof || len(parsed.Segments) > 0
	out := localMediaInspection{
		FileBytes:      info.Size(),
		SHA256:         shaHex,
		MoovBeforeMdat: moovIdx >= 0 && mdatIdx > moovIdx && !isFragmented,
		IsFragmented:   isFragmented,
	}

	if moov.Mvhd != nil && moov.Mvhd.Timescale > 0 && moov.Mvhd.Duration > 0 {
		out.DurationSec = float64(moov.Mvhd.Duration) / float64(moov.Mvhd.Timescale)
	}

	trackTimescale := make(map[uint32]uint32, len(moov.Traks))
	trackTrex := make(map[uint32]*mp4.TrexBox)
	if moov.Mvex != nil {
		for _, trex := range moov.Mvex.Trexs {
			if trex != nil {
				trackTrex[trex.TrackID] = trex
			}
		}
	}

	var progressiveVideoSamples uint32
	for _, trak := range moov.Traks {
		if trak == nil {
			continue
		}
		var trackID uint32
		if trak.Tkhd != nil {
			trackID = trak.Tkhd.TrackID
		}
		handler := ""
		if trak.Mdia != nil && trak.Mdia.Hdlr != nil {
			handler = trak.Mdia.Hdlr.HandlerType
			out.Handlers = append(out.Handlers, handler)
		}
		if trak.Mdia != nil && trak.Mdia.Mdhd != nil && trak.Mdia.Mdhd.Timescale > 0 {
			if trackID > 0 {
				trackTimescale[trackID] = trak.Mdia.Mdhd.Timescale
			}
			if trak.Mdia.Mdhd.Duration > 0 {
				d := float64(trak.Mdia.Mdhd.Duration) / float64(trak.Mdia.Mdhd.Timescale)
				if d > out.DurationSec {
					out.DurationSec = d
				}
			}
		}
		switch handler {
		case "vide":
			out.HasVideo = true
			w, h := extractLocalVideoDims(trak)
			if w > out.Width {
				out.Width = w
			}
			if h > out.Height {
				out.Height = h
			}
			if trak.Mdia != nil && trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil {
				progressiveVideoSamples += countLocalStblSamples(trak.Mdia.Minf.Stbl)
			}
		case "soun":
			out.HasAudio = true
		}
		if trak.Mdia != nil && trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil && trak.Mdia.Minf.Stbl.Stsd != nil {
			for _, child := range trak.Mdia.Minf.Stbl.Stsd.Children {
				out.Codecs = append(out.Codecs, child.Type())
			}
		}
	}

	if isFragmented {
		fragSamples := 0
		durByTrack := make(map[uint32]uint64)
		for _, seg := range parsed.Segments {
			for _, frag := range seg.Fragments {
				if frag.Moof == nil {
					continue
				}
				for _, traf := range frag.Moof.Trafs {
					if traf == nil || traf.Tfhd == nil {
						continue
					}
					tid := traf.Tfhd.TrackID
					trex := trackTrex[tid]
					for _, trun := range traf.Truns {
						if trun == nil {
							continue
						}
						trun.AddSampleDefaultValues(traf.Tfhd, trex)
						for _, s := range trun.Samples {
							durByTrack[tid] += uint64(s.Dur)
							fragSamples++
						}
					}
				}
			}
		}
		if fragSamples == 0 {
			return localMediaInspection{}, errors.New("分片媒体文件缺少有效样本")
		}
		for tid, totalTicks := range durByTrack {
			if ts := trackTimescale[tid]; ts > 0 && totalTicks > 0 {
				d := float64(totalTicks) / float64(ts)
				if d > out.DurationSec {
					out.DurationSec = d
				}
			}
		}
	} else if out.HasVideo && progressiveVideoSamples == 0 {
		return localMediaInspection{}, errors.New("视频轨没有样本")
	}

	return out, nil
}

func checkLocalMoovNotEncrypted(parsed *mp4.File, moov *mp4.MoovBox) error {
	for _, ch := range moov.Children {
		if ch.Type() == "pssh" {
			return errors.New("不支持加密的 MP4 媒体")
		}
	}
	for _, trak := range moov.Traks {
		if trak == nil {
			continue
		}
		if trak.Tkhd != nil && trak.Tkhd.TrackID > 0 && moov.IsEncrypted(trak.Tkhd.TrackID) {
			return errors.New("不支持加密的 MP4 媒体")
		}
		if trak.Mdia == nil || trak.Mdia.Minf == nil || trak.Mdia.Minf.Stbl == nil {
			continue
		}
		stbl := trak.Mdia.Minf.Stbl
		for _, ch := range stbl.Children {
			switch ch.Type() {
			case "senc", "saiz", "saio":
				return errors.New("不支持加密的 MP4 媒体")
			}
		}
		if stbl.Stsd != nil {
			for _, entry := range stbl.Stsd.Children {
				switch entry.Type() {
				case "encv", "enca", "encs", "encf", "enct", "encm":
					return errors.New("不支持加密的 MP4 媒体")
				}
				if vse, ok := entry.(*mp4.VisualSampleEntryBox); ok && vse.Sinf != nil {
					return errors.New("不支持加密的 MP4 媒体")
				}
				if ase, ok := entry.(*mp4.AudioSampleEntryBox); ok && ase.Sinf != nil {
					return errors.New("不支持加密的 MP4 媒体")
				}
			}
		}
	}
	for _, seg := range parsed.Segments {
		for _, frag := range seg.Fragments {
			if frag.Moof == nil {
				continue
			}
			for _, traf := range frag.Moof.Trafs {
				for _, ch := range traf.Children {
					switch ch.Type() {
					case "senc", "saiz", "saio":
						return errors.New("不支持加密的 MP4 媒体")
					}
				}
			}
		}
	}
	return nil
}

func extractLocalVideoDims(trak *mp4.TrakBox) (int, int) {
	var w, h int
	if trak.Tkhd != nil {
		w = int(uint32(trak.Tkhd.Width) >> 16)
		h = int(uint32(trak.Tkhd.Height) >> 16)
	}
	if (w <= 0 || h <= 0) && trak.Mdia != nil && trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil && trak.Mdia.Minf.Stbl.Stsd != nil {
		for _, ch := range trak.Mdia.Minf.Stbl.Stsd.Children {
			if vse, ok := ch.(*mp4.VisualSampleEntryBox); ok {
				if w <= 0 {
					w = int(vse.Width)
				}
				if h <= 0 {
					h = int(vse.Height)
				}
			}
		}
	}
	return w, h
}

func countLocalStblSamples(stbl *mp4.StblBox) uint32 {
	if stbl == nil {
		return 0
	}
	if stbl.Stsz != nil && stbl.Stsz.SampleNumber > 0 {
		return stbl.Stsz.SampleNumber
	}
	if stbl.Stts != nil {
		var total uint32
		for _, c := range stbl.Stts.SampleCount {
			total += c
		}
		return total
	}
	return 0
}

func selectLocalCover(
	ctx context.Context,
	parts []LocalBilibiliPart,
	imagePaths []string,
	folderName string,
	cleanTitle string,
) (path, shaHex string, width, height int, fileBytes int64) {
	if len(imagePaths) == 0 {
		return "", "", 0, 0, 0
	}

	// Build prioritized candidate list:
	// 1. Exact stem match to Part 1 (then subsequent parts)
	// 2. Standard cover names (cover/poster/folder/thumb)
	// 3. Exact match to folder name or clean title
	// 4. Remaining images (preferring non-collision-numbered names like non-".1.jpg")
	ordered := make([]string, 0, len(imagePaths))
	added := make(map[string]bool, len(imagePaths))
	addIfMatch := func(pred func(stem string) bool) {
		for _, p := range imagePaths {
			if added[p] {
				continue
			}
			stem := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
			if pred(stem) {
				added[p] = true
				ordered = append(ordered, p)
			}
		}
	}

	for _, part := range parts {
		partStem := strings.TrimSuffix(filepath.Base(part.SourcePath), filepath.Ext(part.SourcePath))
		addIfMatch(func(stem string) bool { return strings.EqualFold(stem, partStem) })
	}
	addIfMatch(func(stem string) bool {
		switch strings.ToLower(stem) {
		case "cover", "poster", "folder", "thumb", "thumbnail":
			return true
		}
		return false
	})
	if folderName != "" {
		addIfMatch(func(stem string) bool { return strings.EqualFold(stem, folderName) })
	}
	if cleanTitle != "" {
		addIfMatch(func(stem string) bool { return strings.EqualFold(stem, cleanTitle) })
	}
	addIfMatch(func(stem string) bool { return !reLocalCopySuffix.MatchString(stem) })
	addIfMatch(func(string) bool { return true })

	for _, p := range ordered {
		if ctx.Err() != nil {
			return "", "", 0, 0, 0
		}
		if _, err := site.SniffImageExtensionFile(p, ""); err != nil {
			continue
		}
		sz, sum, err := hashLocalFile(ctx, p)
		if err != nil || sz <= 0 {
			continue
		}
		w, h := decodeLocalImageDims(p)
		return p, sum, w, h, sz
	}
	return "", "", 0, 0, 0
}

func decodeLocalImageDims(path string) (int, int) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}

func pairLocalSubtitles(parts []LocalBilibiliPart, subPaths []string) {
	if len(parts) == 0 || len(subPaths) == 0 {
		return
	}
	for _, sp := range subPaths {
		ext := strings.ToLower(filepath.Ext(sp))
		baseNoExt := strings.TrimSuffix(filepath.Base(sp), filepath.Ext(sp))
		partIdx := -1
		langHint := ""

		// 1. Exact stem prefix match: <partStem>.<lang>.srt or <partStem>.srt
		for i, p := range parts {
			pStem := strings.TrimSuffix(filepath.Base(p.SourcePath), filepath.Ext(p.SourcePath))
			if strings.EqualFold(baseNoExt, pStem) {
				partIdx = i
				langHint = ""
				break
			}
			if len(baseNoExt) > len(pStem)+1 && strings.EqualFold(baseNoExt[:len(pStem)], pStem) && baseNoExt[len(pStem)] == '.' {
				partIdx = i
				langHint = baseNoExt[len(pStem)+1:]
				break
			}
		}

		// 2. Leading page number match: "3 xxx.ai-zh.srt" -> Page 3
		if partIdx < 0 {
			if pg, ok, _ := parseLocalPartName(filepath.Base(sp), "", time.Now()); ok {
				for i, p := range parts {
					if p.Page == pg {
						partIdx = i
						if dot := strings.LastIndexByte(baseNoExt, '.'); dot >= 0 {
							langHint = baseNoExt[dot+1:]
						}
						break
					}
				}
			}
		}

		// 3. Single-part fallback
		if partIdx < 0 && len(parts) == 1 {
			partIdx = 0
			if dot := strings.LastIndexByte(baseNoExt, '.'); dot >= 0 {
				langHint = baseNoExt[dot+1:]
			}
		}
		if partIdx < 0 {
			continue
		}

		lan, lanDoc, isAI := parseLocalSubtitleLang(langHint)
		parts[partIdx].Subtitles = append(parts[partIdx].Subtitles, LocalBilibiliSubtitle{
			SourcePath: sp,
			Ext:        ext,
			Language:   lan,
			Name:       lanDoc,
			AI:         isAI,
		})
	}
}

func parseLocalSubtitleLang(raw string) (lan, name string, ai bool) {
	cleaned := strings.TrimSpace(raw)
	if cleaned != "" {
		// Take only the last dot-segment if multi-dotted.
		if dot := strings.LastIndexByte(cleaned, '.'); dot >= 0 {
			cleaned = cleaned[dot+1:]
		}
	}
	low := strings.ToLower(cleaned)
	switch low {
	case "ai-zh", "ai_zh":
		return "ai-zh", "中文（AI）", true
	case "ai-en", "ai_en":
		return "ai-en", "English (AI)", true
	case "ai-ja", "ai_ja":
		return "ai-ja", "日本語（AI）", true
	case "zh", "zh-cn", "zh_cn", "zh-hans", "chs", "sc":
		return "zh-CN", "中文", false
	case "zh-tw", "zh_tw", "zh-hk", "zh-hant", "cht", "tc":
		return "zh-Hant", "中文（繁体）", false
	case "en", "en-us", "en_us", "eng":
		return "en", "English", false
	case "ja", "jp", "jpn":
		return "ja", "日本語", false
	case "ko", "kr", "kor":
		return "ko", "한국어", false
	}
	safe := reLocalSafeLangChr.ReplaceAllString(cleaned, "")
	if safe == "" || len(safe) > 16 {
		return "zh-CN", "中文", false
	}
	return safe, safe, strings.HasPrefix(strings.ToLower(safe), "ai-")
}

func pairLocalDanmaku(parts []LocalBilibiliPart, xmlPaths []string) {
	if len(parts) == 0 || len(xmlPaths) == 0 {
		return
	}
	for _, xp := range xmlPaths {
		if !looksLikeBilibiliDanmakuXML(xp) {
			continue
		}
		baseNoExt := strings.TrimSuffix(filepath.Base(xp), filepath.Ext(xp))
		partIdx := -1
		for i, p := range parts {
			pStem := strings.TrimSuffix(filepath.Base(p.SourcePath), filepath.Ext(p.SourcePath))
			if strings.EqualFold(baseNoExt, pStem) ||
				(len(baseNoExt) > len(pStem)+1 && strings.EqualFold(baseNoExt[:len(pStem)], pStem) && baseNoExt[len(pStem)] == '.') {
				partIdx = i
				break
			}
		}
		if partIdx < 0 {
			if pg, ok, _ := parseLocalPartName(filepath.Base(xp), "", time.Now()); ok {
				for i, p := range parts {
					if p.Page == pg {
						partIdx = i
						break
					}
				}
			}
		}
		if partIdx < 0 && len(parts) == 1 {
			partIdx = 0
		}
		if partIdx >= 0 && parts[partIdx].DanmakuPath == "" {
			parts[partIdx].DanmakuPath = xp
		}
	}
}

func looksLikeBilibiliDanmakuXML(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 4096)
	n, _ := f.Read(buf)
	if n == 0 {
		return false
	}
	head := strings.TrimSpace(strings.TrimPrefix(string(buf[:n]), "\uFEFF"))
	low := strings.ToLower(head)
	if !strings.HasPrefix(low, "<?xml") && !strings.HasPrefix(low, "<i>") {
		return false
	}
	return strings.Contains(low, "<i>") && (strings.Contains(low, "<d p=") || strings.Contains(low, "<chatid>") || strings.Contains(low, "</i>"))
}

func parseLocalSidecars(paths []string, todayEnd time.Time) localSidecarMeta {
	var out localSidecarMeta
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil || len(raw) == 0 {
			continue
		}
		ext := strings.ToLower(filepath.Ext(p))
		switch ext {
		case ".json":
			parseLocalInfoJSON(raw, todayEnd, &out)
		case ".nfo":
			parseLocalNFO(raw, todayEnd, &out)
		}
	}
	return out
}

func parseLocalInfoJSON(raw []byte, todayEnd time.Time, out *localSidecarMeta) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return
	}
	strField := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := doc[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	intField := func(keys ...string) int64 {
		for _, k := range keys {
			switch v := doc[k].(type) {
			case float64:
				if v > 0 {
					return int64(v)
				}
			case string:
				if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n > 0 {
					return n
				}
			}
		}
		return 0
	}
	if out.BVID == "" {
		for _, k := range []string{"bvid", "id", "display_id", "webpage_url"} {
			if s := strField(k); s != "" {
				if m := reLocalBV.FindStringSubmatch(s); len(m) == 2 {
					if norm, ok := validBVID(m[1]); ok {
						out.BVID = norm
						break
					}
				}
			}
		}
	}
	if out.AID == 0 {
		out.AID = intField("aid", "avid")
	}
	if out.Mid == 0 {
		out.Mid = intField("uploader_id", "mid", "author_mid")
	}
	if out.Author == "" {
		out.Author = strField("uploader", "author", "channel")
	}
	if out.Title == "" {
		out.Title = strField("title", "fulltitle")
	}
	if out.Desc == "" {
		out.Desc = strField("description", "desc")
	}
	if out.PubTs == 0 {
		if ts := intField("timestamp", "pubdate", "release_timestamp"); ts > 0 {
			t := time.Unix(ts, 0).In(localImportShanghaiLoc)
			if !t.Before(localImportBiliLaunch) && !t.After(todayEnd) {
				out.PubTs = ts
				out.PubDay = t.Format("2006-01-02")
			}
		}
	}
	if out.PubTs == 0 {
		if ud := strField("upload_date", "release_date"); len(ud) == 8 {
			dateStr := ud[0:4] + "-" + ud[4:6] + "-" + ud[6:8]
			if ts, day, _ := parseLocalDateAndTitle(dateStr, todayEnd); ts > 0 {
				out.PubTs = ts
				out.PubDay = day
			}
		}
	}
}

func parseLocalNFO(raw []byte, todayEnd time.Time, out *localSidecarMeta) {
	type nfoDoc struct {
		Title       string `xml:"title"`
		Plot        string `xml:"plot"`
		Outline     string `xml:"outline"`
		Premiered   string `xml:"premiered"`
		Aired       string `xml:"aired"`
		ReleaseDate string `xml:"releasedate"`
		UniqueID    []struct {
			Type  string `xml:"type,attr"`
			Value string `xml:",chardata"`
		} `xml:"uniqueid"`
		Actor []struct {
			Name string `xml:"name"`
			Role string `xml:"role"`
		} `xml:"actor"`
		Studio string `xml:"studio"`
	}
	var doc nfoDoc
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return
	}
	if out.Title == "" {
		out.Title = strings.TrimSpace(doc.Title)
	}
	if out.Desc == "" {
		out.Desc = firstNonEmpty(strings.TrimSpace(doc.Plot), strings.TrimSpace(doc.Outline))
	}
	if out.PubTs == 0 {
		for _, rawDate := range []string{doc.Premiered, doc.Aired, doc.ReleaseDate} {
			if ts, day, _ := parseLocalDateAndTitle(strings.TrimSpace(rawDate), todayEnd); ts > 0 {
				out.PubTs = ts
				out.PubDay = day
				break
			}
		}
	}
	for _, uid := range doc.UniqueID {
		val := strings.TrimSpace(uid.Value)
		if val == "" {
			continue
		}
		if out.BVID == "" {
			if m := reLocalBV.FindStringSubmatch(val); len(m) == 2 {
				if norm, ok := validBVID(m[1]); ok {
					out.BVID = norm
				}
			}
		}
		if out.Mid == 0 && (strings.EqualFold(uid.Type, "mid") || strings.EqualFold(uid.Type, "uid") || strings.EqualFold(uid.Type, "bilibili_mid")) {
			if mid, err := strconv.ParseInt(val, 10, 64); err == nil && mid > 0 {
				out.Mid = mid
			}
		}
	}
	if out.Author == "" {
		if len(doc.Actor) > 0 && strings.TrimSpace(doc.Actor[0].Name) != "" {
			out.Author = strings.TrimSpace(doc.Actor[0].Name)
		} else if strings.TrimSpace(doc.Studio) != "" {
			out.Author = strings.TrimSpace(doc.Studio)
		}
	}
}

func matchExistingForDedup(
	cand LocalBilibiliCandidate,
	idx *existingLibraryIndex,
	coverScanCount map[string]int,
) (library.ItemMetadata, bool) {
	if idx == nil {
		return library.ItemMetadata{}, false
	}
	// 1. Exact ItemKey (covers both real BVID and previously imported legacy_<12hex>).
	if cand.ItemKey != "" {
		if ex, ok := idx.byItemKey[cand.ItemKey]; ok {
			return ex, true
		}
	}
	// 2. Exact video file SHA-256 match (every part matches the same existing item).
	if len(cand.Parts) > 0 {
		var matched library.ItemMetadata
		allMatch := true
		for i, p := range cand.Parts {
			ex, ok := idx.byVideoSHA[strings.ToLower(p.SourceSHA256)]
			if !ok {
				allMatch = false
				break
			}
			if i == 0 {
				matched = ex
			} else if ex.ItemKey != matched.ItemKey {
				allMatch = false
				break
			}
		}
		if allMatch && matched.ItemKey != "" {
			return matched, true
		}
	}
	// 3. Exact cover SHA-256 + <= 1.0s duration + <= 1d publish date parity, guarded against
	// reused covers and distinct same-day cuts.
	if cand.CoverSHA256 != "" {
		matches := idx.byCoverSHA[strings.ToLower(cand.CoverSHA256)]
		if len(matches) > 0 {
			candDur := candidateExactDurationSec(cand)
			sharedCover := coverScanCount[cand.CoverSHA256] > 1 || len(matches) > 1
			normCandTitle := normalizeLocalImportTitle(cand.Title)
			for _, ex := range matches {
				if !partCountCompatible(cand, ex) {
					continue
				}
				if !datesWithinOneDay(cand.PubTs, ex.PubTs) {
					continue
				}
				exDur := existingDurationSec(ex)
				if exDur <= 0 || math.Abs(candDur-exDur) > 1.0 {
					continue
				}
				if sharedCover {
					normExTitle := normalizeLocalImportTitle(ex.Title)
					if normCandTitle == "" || normExTitle == "" || normCandTitle != normExTitle {
						continue
					}
				}
				return ex, true
			}
		}
	}
	return library.ItemMetadata{}, false
}

// matchExistingForPossibleDedup detects likely duplicates against already-cached
// library items of the same author when cover bytes differ slightly or cover is
// missing: same author + publish date within +-1 day + compatible part count +
// duration within 1.5s + high title similarity.
func matchExistingForPossibleDedup(
	cand LocalBilibiliCandidate,
	idx *existingLibraryIndex,
) (library.ItemMetadata, bool) {
	if idx == nil || cand.AuthorMid <= 0 || cand.PubTs <= 0 {
		return library.ItemMetadata{}, false
	}
	candDur := candidateExactDurationSec(cand)
	if candDur <= 0 {
		return library.ItemMetadata{}, false
	}
	midPrefix := strconv.FormatInt(cand.AuthorMid, 10) + "\x00"
	for _, delta := range []int64{0, -86400, 86400} {
		dayKey := shanghaiDayKey(cand.PubTs + delta)
		for _, ex := range idx.byMidDay[midPrefix+dayKey] {
			if !partCountCompatible(cand, ex) {
				continue
			}
			exDur := existingDurationSec(ex)
			if exDur <= 0 || math.Abs(candDur-exDur) > 1.5 {
				continue
			}
			if !localTitlesHighlySimilar(cand.Title, ex.Title) {
				continue
			}
			return ex, true
		}
	}
	return library.ItemMetadata{}, false
}

// markCrossFolderPartOverlaps flags ready candidates within the same scan whose
// part video SHA-256 hashes are a strict subset of (or partially overlap with)
// another candidate in the same scan, preventing silent double-import of P1
// across overlapping 1P and multi-P directories.
func markCrossFolderPartOverlaps(candidates []LocalBilibiliCandidate) {
	partSets := make([]map[string]bool, len(candidates))
	for i := range candidates {
		c := &candidates[i]
		if c.Status != LocalImportStatusReady || len(c.Parts) == 0 {
			continue
		}
		set := make(map[string]bool, len(c.Parts))
		for _, p := range c.Parts {
			sha := strings.ToLower(strings.TrimSpace(p.SourceSHA256))
			if sha != "" {
				set[sha] = true
			}
		}
		if len(set) > 0 {
			partSets[i] = set
		}
	}

	// Pass 1: strict subset (e.g., 1P folder whose SHA is already part of a 2P folder).
	for i := range candidates {
		setI := partSets[i]
		if len(setI) == 0 {
			continue
		}
		bestSuper := -1
		for j := range candidates {
			if i == j || len(partSets[j]) <= len(setI) {
				continue
			}
			allIn := true
			for sha := range setI {
				if !partSets[j][sha] {
					allIn = false
					break
				}
			}
			if allIn {
				if bestSuper < 0 || len(partSets[j]) > len(partSets[bestSuper]) {
					bestSuper = j
				}
			}
		}
		if bestSuper >= 0 {
			candidates[i].PossibleDuplicate = true
			candidates[i].Selected = false
			candidates[i].DuplicateHint = "视频内容已包含在本次扫描的 " + candidates[bestSuper].RelDir + " 中，默认不勾选"
		}
	}

	// Pass 2: partial non-subset overlap between two remaining candidates (flag the later one).
	shaOwner := make(map[string]int)
	for i := range candidates {
		setI := partSets[i]
		if len(setI) == 0 || candidates[i].PossibleDuplicate {
			continue
		}
		overlapIdx := -1
		for _, p := range candidates[i].Parts {
			sha := strings.ToLower(strings.TrimSpace(p.SourceSHA256))
			if sha == "" {
				continue
			}
			if owner, exists := shaOwner[sha]; exists && owner != i {
				overlapIdx = owner
				break
			}
		}
		if overlapIdx >= 0 {
			candidates[i].PossibleDuplicate = true
			candidates[i].Selected = false
			candidates[i].DuplicateHint = "部分分 P 与本次扫描的 " + candidates[overlapIdx].RelDir + " 字节完全相同，默认不勾选"
			continue
		}
		for sha := range setI {
			shaOwner[sha] = i
		}
	}
}

func localTitlesHighlySimilar(a, b string) bool {
	normA := normalizeLocalImportTitle(a)
	normB := normalizeLocalImportTitle(b)
	ra := []rune(normA)
	rb := []rune(normB)
	if len(ra) == 0 || len(rb) == 0 {
		return false
	}
	if normA == normB && len(ra) >= 2 {
		return true
	}
	shortR, longR := ra, rb
	shortS, longS := normA, normB
	if len(shortR) > len(longR) {
		shortR, longR = rb, ra
		shortS, longS = normB, normA
	}
	if len(shortR) >= 4 {
		if strings.HasPrefix(longS, shortS) && len(shortR)*2 >= len(longR) {
			return true
		}
		if strings.Contains(longS, shortS) && len(shortR)*3 >= len(longR)*2 {
			return true
		}
		// Rune-bigram Jaccard similarity for minor mid-title edits.
		bigramsA := make(map[string]struct{}, len(ra)-1)
		for i := 0; i+1 < len(ra); i++ {
			bigramsA[string(ra[i:i+2])] = struct{}{}
		}
		bigramsB := make(map[string]struct{}, len(rb)-1)
		for i := 0; i+1 < len(rb); i++ {
			bigramsB[string(rb[i:i+2])] = struct{}{}
		}
		inter := 0
		for bg := range bigramsA {
			if _, ok := bigramsB[bg]; ok {
				inter++
			}
		}
		union := len(bigramsA) + len(bigramsB) - inter
		if union > 0 && float64(inter)/float64(union) >= 0.65 {
			return true
		}
	}
	return false
}

func matchExistingForSiblingVote(cand LocalBilibiliCandidate, idx *existingLibraryIndex) (library.ItemMetadata, bool) {
	if idx == nil {
		return library.ItemMetadata{}, false
	}
	candDur := candidateExactDurationSec(cand)
	// 1. Cover SHA-256 match with duration/date check.
	if cand.CoverSHA256 != "" {
		matches := idx.byCoverSHA[strings.ToLower(cand.CoverSHA256)]
		var hit library.ItemMetadata
		hitCount := 0
		for _, ex := range matches {
			if ex.Author.Mid <= 0 || ex.Via != nil {
				continue
			}
			exDur := existingDurationSec(ex)
			if candDur > 0 && exDur > 0 && math.Abs(candDur-exDur) > 1.0 {
				continue
			}
			if cand.PubTs > 0 && ex.PubTs > 0 && !datesWithinOneDay(cand.PubTs, ex.PubTs) {
				continue
			}
			hit = ex
			hitCount++
		}
		if hitCount == 1 {
			return hit, true
		}
	}
	// 2. Exact normalized title + date parity + duration <= 1.0s.
	normT := normalizeLocalImportTitle(cand.Title)
	if normT != "" && cand.PubTs > 0 && candDur > 0 {
		var hit library.ItemMetadata
		mids := make(map[int64]bool)
		for _, delta := range []int64{-86400, 0, 86400} {
			dayKey := shanghaiDayKey(cand.PubTs + delta)
			for _, ex := range idx.byNormTitleDate[normT+"\x00"+dayKey] {
				if ex.Author.Mid <= 0 || ex.Via != nil {
					continue
				}
				exDur := existingDurationSec(ex)
				if exDur <= 0 || math.Abs(candDur-exDur) > 1.0 {
					continue
				}
				mids[ex.Author.Mid] = true
				hit = ex
			}
		}
		if len(mids) == 1 {
			return hit, true
		}
	}
	return library.ItemMetadata{}, false
}

func recordSiblingVote(votes map[string]map[int64]bool, folderAuthor string, item library.ItemMetadata) {
	folderAuthor = strings.TrimSpace(folderAuthor)
	if folderAuthor == "" || item.Author.Mid <= 0 {
		return
	}
	// Skip collab/forward items whose folder owner differs from uploader.
	if item.Via != nil {
		return
	}
	if votes[folderAuthor] == nil {
		votes[folderAuthor] = make(map[int64]bool)
	}
	votes[folderAuthor][item.Author.Mid] = true
}

func normalizeAuthorOverrides(raw map[string]string) map[string]int64 {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]int64, len(raw))
	for k, v := range raw {
		name := strings.TrimSpace(k)
		if name == "" {
			continue
		}
		normUID, err := site.NormalizeUID(site.Bilibili, v)
		if err != nil {
			continue
		}
		if mid, err := strconv.ParseInt(normUID, 10, 64); err == nil && mid > 0 {
			out[name] = mid
		}
	}
	return out
}

func resolveLocalCandidateAuthor(
	cand LocalBilibiliCandidate,
	overrides map[string]int64,
	siblingVotes map[string]map[int64]bool,
	idx *existingLibraryIndex,
) (uid string, mid int64, name string, source string) {
	folderAuthor := strings.TrimSpace(cand.FolderAuthor)

	nameForMid := func(m int64, fallback string) string {
		if idx != nil {
			if n := strings.TrimSpace(idx.nameByMid[m]); n != "" {
				return n
			}
		}
		if fallback != "" {
			return fallback
		}
		return fmt.Sprintf("UID %d", m)
	}

	// 1. Explicit override map.
	if folderAuthor != "" {
		if ovMid, ok := overrides[folderAuthor]; ok && ovMid > 0 {
			return strconv.FormatInt(ovMid, 10), ovMid, nameForMid(ovMid, folderAuthor), LocalUIDSourceOverride
		}
	}

	// 2. Sidecar explicit numeric mid.
	if cand.sidecarMid > 0 {
		return strconv.FormatInt(cand.sidecarMid, 10), cand.sidecarMid, nameForMid(cand.sidecarMid, folderAuthor), LocalUIDSourceSidecar
	}

	// 3. Sibling co-occurrence unanimous numeric mid vote.
	if folderAuthor != "" {
		if mids := siblingVotes[folderAuthor]; len(mids) == 1 {
			for m := range mids {
				return strconv.FormatInt(m, 10), m, nameForMid(m, folderAuthor), LocalUIDSourceLibrarySibling
			}
		}
	}

	// 4. Exact match against subscriptions.json Bilibili account names (acc.Name).
	if folderAuthor != "" && idx != nil {
		if subMids := idx.subMidsByName[folderAuthor]; len(subMids) == 1 {
			for m, accName := range subMids {
				return strconv.FormatInt(m, 10), m, firstNonEmpty(accName, folderAuthor), LocalUIDSourceSubscription
			}
		}
	}

	// 5. Unique match against library.db author_name.
	if folderAuthor != "" && idx != nil {
		if libMids := idx.midsByAuthor[folderAuthor]; len(libMids) == 1 {
			for m, libName := range libMids {
				return strconv.FormatInt(m, 10), m, firstNonEmpty(libName, folderAuthor), LocalUIDSourceLibraryName
			}
		}
	}

	// 6. Deterministic synthetic local bucket or unknown.
	if folderAuthor != "" {
		return syntheticLocalAuthorUID(folderAuthor), 0, folderAuthor, LocalUIDSourceSynthetic
	}
	return "unknown", 0, "未知 UP 主", LocalUIDSourceUnknown
}

func syntheticLocalAuthorUID(authorName string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(authorName)))
	return "local_" + hex.EncodeToString(sum[:4])
}

func candidateExactDurationSec(cand LocalBilibiliCandidate) float64 {
	var sum float64
	for _, p := range cand.Parts {
		sum += p.DurationSec
	}
	if sum > 0 {
		return sum
	}
	return float64(cand.Duration)
}

func existingDurationSec(ex library.ItemMetadata) float64 {
	var sum int
	for _, p := range ex.Parts {
		if p.Duration > 0 {
			sum += p.Duration
		}
	}
	if sum > 0 {
		return float64(sum)
	}
	var mediaSum int
	for _, m := range ex.Media {
		if m.Role == "video" && m.Duration > 0 {
			mediaSum += m.Duration
		}
	}
	if mediaSum > 0 {
		return float64(mediaSum)
	}
	return float64(ex.Duration)
}

func partCountCompatible(cand LocalBilibiliCandidate, ex library.ItemMetadata) bool {
	exParts := len(ex.Parts)
	if exParts == 0 {
		for _, m := range ex.Media {
			if m.Role == "video" {
				exParts++
			}
		}
	}
	if exParts == 0 {
		return len(cand.Parts) == 1
	}
	return exParts == len(cand.Parts)
}

func datesWithinOneDay(tsA, tsB int64) bool {
	if tsA <= 0 || tsB <= 0 {
		return false
	}
	dayA := shanghaiDayIndex(tsA)
	dayB := shanghaiDayIndex(tsB)
	diff := dayA - dayB
	if diff < 0 {
		diff = -diff
	}
	return diff <= 1
}

func shanghaiDayIndex(ts int64) int64 {
	t := time.Unix(ts, 0).In(localImportShanghaiLoc)
	noonUTC := time.Date(t.Year(), t.Month(), t.Day(), 12, 0, 0, 0, time.UTC)
	return noonUTC.Unix() / 86400
}

func shanghaiDayKey(ts int64) string {
	return time.Unix(ts, 0).In(localImportShanghaiLoc).Format("2006-01-02")
}

func normalizeLocalImportTitle(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func localRelSlash(root, target string) string {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return filepath.Base(target)
	}
	return filepath.ToSlash(rel)
}

func hashLocalFile(ctx context.Context, path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return 0, "", errors.New("not a regular file")
	}
	h := sha256.New()
	buf := make([]byte, localImportStreamBuf)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			total += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return 0, "", rerr
		}
	}
	return total, hex.EncodeToString(h.Sum(nil)), nil
}

type localCtxReadSeeker struct {
	*os.File
	ctx context.Context
}

func (r localCtxReadSeeker) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.File.Read(p)
}

func (r localCtxReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.File.Seek(offset, whence)
}
