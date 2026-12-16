package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

const (
	selfHealFileName      = "self-heal.json"
	selfHealSchemaVersion = 1

	// selfHealMarkerSwapV1 gates the one-time startup stock self-heal scan
	// for issue #291 (swap recovery / quarantine / missing / adopt).
	selfHealMarkerSwapV1 = "swap_recovery_v1"

	// selfHealMarkerHashMismatchLocalModifiedV1 gates the one-time startup stock
	// self-heal pass for issue #292 (mark valid hash-mismatched local media as
	// LocallyModified with actual SHA-256 and dimensions).
	selfHealMarkerHashMismatchLocalModifiedV1 = "hash_mismatch_local_modified_v1"

	// selfHealMarkerMediaIDOfflineBackfillV2 gates the one-time startup stock
	// self-heal pass for issue #295 (offline derivation of missing Douyin/Weibo/X
	// media IDs and marking un-derivable items NeedsMediaIDBackfill). v2 reruns it
	// once so stock Weibo single videos pick up the ObjectID from their own video
	// card link (#404).
	selfHealMarkerMediaIDOfflineBackfillV2 = "media_id_offline_backfill_v2"

	// selfHealMarkerBiliVideoTextHistoryBackfillV1 gates the one-time startup stock
	// self-heal pass for issue #294 (offline backfill of historical Bilibili video
	// titles and descriptions from library.db feed_items and history.json).
	selfHealMarkerBiliVideoTextHistoryBackfillV1 = "bili_video_text_history_backfill_v1"

	// selfHealMarkerStockQualityRecheckSeedV1 gates the one-time startup stock
	// self-heal pass for issue #297 (offline scan of stock items cached within 72h
	// of publish and never quality-rechecked, seeding per-site quality_recheck
	// tasks in cache-queue.json v3).
	selfHealMarkerStockQualityRecheckSeedV1 = "stock_quality_recheck_seed_v1"

	// selfHealMarkerStockBiliProbedRecheckSeedV1 gates the one-time startup stock
	// self-heal pass for issue #298 (offline scan of Bilibili videos past PubTs+72h
	// with missing or pre-72h Available.ProbedAt and no subsequent post-72h
	// probe/recheck, releasing Gate B & C once and seeding quality_recheck).
	selfHealMarkerStockBiliProbedRecheckSeedV1 = "stock_bili_probed_recheck_seed_v1"

	// selfHealMarkerStockDyWbRetryRecheckSeedV1 gates the one-time startup stock
	// self-heal pass for issue #299 (offline read-only scan of Douyin items with
	// legacy OriginalState=="unavailable" && OriginalStateReason=="" and Weibo
	// items with Checked* missing reason/time, seeding quality_recheck once).
	selfHealMarkerStockDyWbRetryRecheckSeedV1 = "stock_dy_wb_retry_recheck_seed_v1"

	// selfHealMarkerWeiboBlockedCardCoverV1 gates the one-time startup stock
	// self-heal pass for issue #348 (offline metadata-only repair of card-only
	// Weibo posts left partial solely by an off-allowlist card cover blocked error).
	selfHealMarkerWeiboBlockedCardCoverV1 = "weibo_blocked_card_cover_v1"

	// selfHealMarkerDouyinStory25BackfillV1 gates the one-time startup stock
	// self-heal pass for issue #392 (offline recovery seeding for Douyin Story25
	// works previously blocked by story_25_filter across failed/partial download
	// tasks, partial library items, and unavailable subscription auto-cache rows).
	selfHealMarkerDouyinStory25BackfillV1 = "douyin_story25_backfill_v1"

	// selfHealMarkerWeiboVideoValidationBackfillV1 gates the one-time startup
	// stock self-heal pass for issue #399 (offline recovery seeding for Weibo
	// downloads previously failing with stale single-MP4 duration mismatch,
	// audio-only 1034: missing video track, or legacy off-allowlist external
	// video hosts).
	selfHealMarkerWeiboVideoValidationBackfillV1 = "weibo_video_validation_backfill_v1"

	// selfHealMarkerStockXUnidentifiedQuoteRecheckSeedV1 gates the one-time
	// startup pass for issue #414: X items whose quote was stored as an
	// unavailable origin without an ID while their links still carry the quoted
	// post's URL (the #412 misreading) are seeded into quality_recheck once.
	selfHealMarkerStockXUnidentifiedQuoteRecheckSeedV1 = "stock_x_unidentified_quote_recheck_seed_v1"

	// selfHealMarkerMP4ElstDurationBackfillV1 gates the one-time startup stock
	// self-heal pass for issue #479 (offline repair of progressive MP4 durations
	// inflated by edit-list elst pre-roll offsets and exact-match dismissal of
	// false-positive duration-change conflicts).
	selfHealMarkerMP4ElstDurationBackfillV1 = "mp4_elst_duration_backfill_v1"

	// selfHealMarkerVideoQualityMetadataBackfillV1 gates the one-time startup
	// stock self-heal pass that lazily probes on-disk MP4 headers to backfill
	// strictly missing video quality metadata (X/Douyin FPS, Bilibili/Weibo
	// Bitrate, Douyin notePages[].VideoInfo) and releases stuck historical
	// quality-recheck traps (Douyin gear/quality mismatch, legacy empty-reason
	// originalState, and Bilibili premature QualityRecheckedAt before PubTs+72h).
	selfHealMarkerVideoQualityMetadataBackfillV1 = "video_quality_metadata_backfill_v1"

	// QuarantineNoticeSourceSwapRecovery identifies quarantine notices produced
	// by interrupted swap recovery / startup self-heal (#291).
	QuarantineNoticeSourceSwapRecovery = "swap_recovery"

	// QuarantineNoticeSourceAutoSwapFallback identifies quarantine notices
	// produced by commitStagedItemSwap's automatic fallback (#292).
	QuarantineNoticeSourceAutoSwapFallback = download.QuarantineNoticeSourceAutoSwapFallback

	// QuarantineNoticeSourceLocallyModified identifies quarantine notices
	// produced when a locally-modified file is quarantined before replacement (#292).
	QuarantineNoticeSourceLocallyModified = download.QuarantineNoticeSourceLocallyModified
)

// SelfHealMarkerRecord records one completed one-time startup self-heal pass
// inside self-heal.json so the scan does not repeat on every launch.
type SelfHealMarkerRecord struct {
	CompletedAt string         `json:"completedAt"`
	Stats       map[string]int `json:"stats,omitempty"`
}

// QuarantineNoticeDTO describes quarantined leftover files inside a cached item
// surfaced on Tasks › 待处理. It stores ONLY the quarantine directory basename
// and cleaned item-relative paths — never absolute paths, URLs, or credentials.
type QuarantineNoticeDTO struct {
	ID            string   `json:"id"`
	ItemKey       string   `json:"itemKey"`
	Site          string   `json:"site"`
	Kind          string   `json:"kind"`
	Title         string   `json:"title"`
	QuarantineDir string   `json:"quarantineDir"`
	Files         []string `json:"files"`
	Reason        string   `json:"reason"`
	Source        string   `json:"source"`
	DetectedAt    string   `json:"detectedAt"`
}

type selfHealFile struct {
	Version           int                             `json:"version"`
	Markers           map[string]SelfHealMarkerRecord `json:"markers,omitempty"`
	QuarantineNotices []QuarantineNoticeDTO           `json:"quarantineNotices,omitempty"`
}

type selfHealStore struct {
	b     *Backend
	path  string
	clock CacheQueueClock

	mu      sync.Mutex
	markers map[string]SelfHealMarkerRecord
	notices []QuarantineNoticeDTO
}

var (
	quarantineNoticeIDPattern = regexp.MustCompile(`^qn_[a-f0-9]{20}$`)
	selfHealSourcePattern     = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)
)

func newSelfHealStore(b *Backend, filePath string, clock CacheQueueClock) (*selfHealStore, string, error) {
	if clock == nil {
		clock = realCacheQueueClock{}
	}
	s := &selfHealStore{
		b:       b,
		path:    filePath,
		clock:   clock,
		markers: make(map[string]SelfHealMarkerRecord),
	}
	backup, err := s.loadFromDiskLocked()
	if err != nil {
		return nil, backup, err
	}
	return s, backup, nil
}

func (s *selfHealStore) nowRFC3339() string {
	return s.clock.Now().UTC().Format(time.RFC3339)
}

func (s *selfHealStore) sanitizeText(raw string) string {
	if s != nil && s.b != nil {
		raw = s.b.redactStoredSecrets(raw)
	}
	return sanitizeConflictText(raw)
}

func makeQuarantineNoticeID(itemKey, quarantineDir string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(itemKey) + "\x00" + strings.TrimSpace(quarantineDir)))
	return "qn_" + hex.EncodeToString(sum[:10])
}

func sanitizeQuarantineRelList(files []string) []string {
	if len(files) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(files))
	out := make([]string, 0, len(files))
	for _, raw := range files {
		rel := strings.TrimSpace(filepath.ToSlash(raw))
		if rel == "" || strings.Contains(rel, "://") || strings.ContainsAny(rel, "\\:\x00?#&=") || strings.Contains(rel, "..") {
			continue
		}
		clean := path.Clean(strings.TrimLeft(rel, "/"))
		if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
			continue
		}
		if conflictCDNHostPattern.MatchString(clean) || queueSecretKVPattern.MatchString(clean) {
			continue
		}
		key := strings.ToLower(clean)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, clean)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *selfHealStore) sanitizeNotice(in QuarantineNoticeDTO) (QuarantineNoticeDTO, bool) {
	canonKey, ok := library.ValidateCanonicalItemKey(in.ItemKey)
	if !ok {
		return QuarantineNoticeDTO{}, false
	}
	parts := strings.SplitN(canonKey, ":", 3)
	if len(parts) != 3 {
		return QuarantineNoticeDTO{}, false
	}
	siteName, kind := parts[0], parts[1]

	qDir := strings.TrimSpace(in.QuarantineDir)
	if qDir == "" || strings.ContainsAny(qDir, "/\\:\x00?#&=") || strings.Contains(qDir, "..") {
		return QuarantineNoticeDTO{}, false
	}
	if !library.IsQuarantineDirName(qDir) {
		return QuarantineNoticeDTO{}, false
	}

	files := sanitizeQuarantineRelList(in.Files)
	if len(files) == 0 {
		return QuarantineNoticeDTO{}, false
	}

	id := strings.TrimSpace(in.ID)
	if !quarantineNoticeIDPattern.MatchString(id) {
		id = makeQuarantineNoticeID(canonKey, qDir)
	}

	title := s.sanitizeText(in.Title)
	if title == "" {
		title = kind
	}
	reason := s.sanitizeText(in.Reason)
	if reason == "" {
		reason = "中断替换残留文件已移入条目隔离目录（未删除）"
	}
	src := strings.ToLower(strings.TrimSpace(in.Source))
	if !selfHealSourcePattern.MatchString(src) {
		src = QuarantineNoticeSourceSwapRecovery
	}
	detectedAt := sanitizeCursorFallbackRFC3339(in.DetectedAt)
	if detectedAt == "" {
		detectedAt = s.nowRFC3339()
	}

	return QuarantineNoticeDTO{
		ID:            id,
		ItemKey:       canonKey,
		Site:          siteName,
		Kind:          kind,
		Title:         title,
		QuarantineDir: qDir,
		Files:         files,
		Reason:        reason,
		Source:        src,
		DetectedAt:    detectedAt,
	}, true
}

func sanitizeSelfHealStats(in map[string]int) map[string]int {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]int, len(in))
	for k, v := range in {
		cleanKey := strings.TrimSpace(k)
		if cleanKey == "" || len(cleanKey) > 64 || !selfHealSourcePattern.MatchString(strings.ToLower(cleanKey)) {
			continue
		}
		if v < 0 {
			v = 0
		}
		out[cleanKey] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *selfHealStore) loadFromDiskLocked() (string, error) {
	if strings.TrimSpace(s.path) == "" {
		return "", nil
	}
	raw, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var doc selfHealFile
	if jErr := json.Unmarshal(raw, &doc); jErr != nil {
		backup, bErr := storage.BackupCorruptFile(s.path)
		if bErr != nil {
			return "", bErr
		}
		_ = os.Remove(s.path)
		return backup, nil
	}
	if doc.Version > selfHealSchemaVersion {
		return "", &storage.NewerDataError{
			File:      selfHealFileName,
			Found:     doc.Version,
			Supported: selfHealSchemaVersion,
		}
	}
	for k, rec := range doc.Markers {
		key := strings.ToLower(strings.TrimSpace(k))
		if !selfHealSourcePattern.MatchString(key) {
			continue
		}
		at := sanitizeCursorFallbackRFC3339(rec.CompletedAt)
		if at == "" {
			continue
		}
		s.markers[key] = SelfHealMarkerRecord{
			CompletedAt: at,
			Stats:       sanitizeSelfHealStats(rec.Stats),
		}
	}
	seen := make(map[string]int, len(doc.QuarantineNotices))
	for _, n := range doc.QuarantineNotices {
		clean, ok := s.sanitizeNotice(n)
		if !ok {
			continue
		}
		dedupeKey := strings.ToLower(clean.ItemKey) + "\x00" + clean.QuarantineDir
		if idx, exists := seen[dedupeKey]; exists {
			s.notices[idx].Files = sanitizeQuarantineRelList(append(s.notices[idx].Files, clean.Files...))
			continue
		}
		seen[dedupeKey] = len(s.notices)
		s.notices = append(s.notices, clean)
	}
	return "", nil
}

func (s *selfHealStore) saveLocked() error {
	if strings.TrimSpace(s.path) == "" {
		return nil
	}
	markersCopy := make(map[string]SelfHealMarkerRecord, len(s.markers))
	for k, v := range s.markers {
		cp := SelfHealMarkerRecord{CompletedAt: v.CompletedAt}
		if len(v.Stats) > 0 {
			cp.Stats = maps.Clone(v.Stats)
		}
		markersCopy[k] = cp
	}
	noticesCopy := make([]QuarantineNoticeDTO, len(s.notices))
	for i, n := range s.notices {
		cp := n
		cp.Files = append([]string(nil), n.Files...)
		noticesCopy[i] = cp
	}
	doc := selfHealFile{
		Version:           selfHealSchemaVersion,
		Markers:           markersCopy,
		QuarantineNotices: noticesCopy,
	}
	return storage.WriteJSONAtomic(s.path, doc, 0o600)
}

func (s *selfHealStore) hasMarker(name string) bool {
	if s == nil {
		return false
	}
	key := strings.ToLower(strings.TrimSpace(name))
	s.mu.Lock()
	_, ok := s.markers[key]
	s.mu.Unlock()
	return ok
}

func (s *selfHealStore) marker(name string) (SelfHealMarkerRecord, bool) {
	if s == nil {
		return SelfHealMarkerRecord{}, false
	}
	key := strings.ToLower(strings.TrimSpace(name))
	s.mu.Lock()
	rec, ok := s.markers[key]
	s.mu.Unlock()
	if !ok {
		return SelfHealMarkerRecord{}, false
	}
	if len(rec.Stats) > 0 {
		rec.Stats = maps.Clone(rec.Stats)
	}
	return rec, true
}

func (s *selfHealStore) markCompleted(name string, stats map[string]int) error {
	if s == nil {
		return nil
	}
	key := strings.ToLower(strings.TrimSpace(name))
	if !selfHealSourcePattern.MatchString(key) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.markers[key] = SelfHealMarkerRecord{
		CompletedAt: s.nowRFC3339(),
		Stats:       sanitizeSelfHealStats(stats),
	}
	return s.saveLocked()
}

func (s *selfHealStore) addQuarantineNotice(in QuarantineNoticeDTO) (QuarantineNoticeDTO, bool, error) {
	if s == nil {
		return QuarantineNoticeDTO{}, false, nil
	}
	clean, ok := s.sanitizeNotice(in)
	if !ok {
		return QuarantineNoticeDTO{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.notices {
		if strings.EqualFold(s.notices[i].ItemKey, clean.ItemKey) && s.notices[i].QuarantineDir == clean.QuarantineDir {
			mergedFiles := sanitizeQuarantineRelList(append(s.notices[i].Files, clean.Files...))
			s.notices[i].Files = mergedFiles
			if clean.Title != "" {
				s.notices[i].Title = clean.Title
			}
			if clean.Reason != "" {
				s.notices[i].Reason = clean.Reason
			}
			saved := s.notices[i]
			saved.Files = append([]string(nil), saved.Files...)
			if err := s.saveLocked(); err != nil {
				return QuarantineNoticeDTO{}, false, err
			}
			return saved, true, nil
		}
	}
	s.notices = append(s.notices, clean)
	saved := clean
	saved.Files = append([]string(nil), saved.Files...)
	if err := s.saveLocked(); err != nil {
		s.notices = s.notices[:len(s.notices)-1]
		return QuarantineNoticeDTO{}, false, err
	}
	return saved, true, nil
}

func (s *selfHealStore) listQuarantineNotices() []QuarantineNoticeDTO {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	out := make([]QuarantineNoticeDTO, len(s.notices))
	for i, n := range s.notices {
		cp := n
		cp.Files = append([]string(nil), n.Files...)
		out[i] = cp
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].DetectedAt != out[j].DetectedAt {
			return out[i].DetectedAt > out[j].DetectedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (s *selfHealStore) pendingQuarantineNoticeCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	n := len(s.notices)
	s.mu.Unlock()
	return n
}

func (s *selfHealStore) findQuarantineNotice(id string) (QuarantineNoticeDTO, bool) {
	if s == nil {
		return QuarantineNoticeDTO{}, false
	}
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return QuarantineNoticeDTO{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.notices {
		if n.ID == cleanID {
			cp := n
			cp.Files = append([]string(nil), n.Files...)
			return cp, true
		}
	}
	return QuarantineNoticeDTO{}, false
}

// dismissQuarantineNotice removes only the notice record from self-heal.json.
// It NEVER deletes or modifies quarantined files on disk.
func (s *selfHealStore) dismissQuarantineNotice(id string) (QuarantineNoticeDTO, bool, error) {
	if s == nil {
		return QuarantineNoticeDTO{}, false, nil
	}
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return QuarantineNoticeDTO{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := -1
	for i := range s.notices {
		if s.notices[i].ID == cleanID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return QuarantineNoticeDTO{}, false, nil
	}
	removed := s.notices[idx]
	prev := append([]QuarantineNoticeDTO(nil), s.notices...)
	s.notices = append(s.notices[:idx], s.notices[idx+1:]...)
	if err := s.saveLocked(); err != nil {
		s.notices = prev
		return QuarantineNoticeDTO{}, false, err
	}
	return removed, true, nil
}

// recordDownloadQuarantineNotice persists a download-layer quarantine notice
// (e.g. auto-swap fallback or locally-modified file quarantined before replace)
// into self-heal.json and publishes EventQuarantineNoticesChanged.
func (b *Backend) recordDownloadQuarantineNotice(n download.QuarantineNotice) {
	if b == nil || b.selfHeal == nil {
		return
	}
	saved, ok, err := b.selfHeal.addQuarantineNotice(QuarantineNoticeDTO{
		ItemKey:       n.ItemKey,
		Site:          n.Site,
		Kind:          n.Kind,
		Title:         n.Title,
		QuarantineDir: n.QuarantineDir,
		Files:         n.Files,
		Reason:        n.Reason,
		Source:        n.Source,
	})
	if err == nil && ok && b.events != nil {
		b.events.PublishSite(EventQuarantineNoticesChanged, saved.Site, saved.ID)
	}
}

// ListQuarantineNotices returns all active quarantine notices sorted newest first.
func (b *Backend) ListQuarantineNotices() ([]QuarantineNoticeDTO, error) {
	if b == nil {
		return nil, nil
	}
	if err := b.requireDesktop(); err != nil {
		return nil, err
	}
	if b.selfHeal == nil {
		return nil, nil
	}
	notices := b.selfHeal.listQuarantineNotices()
	for i := range notices {
		if (notices[i].Title == "" || notices[i].Title == notices[i].Kind) && b.lib != nil {
			if meta, ok, err := b.lib.GetItemMetaOnly(notices[i].ItemKey); err == nil && ok {
				if title := b.selfHeal.sanitizeText(firstNonEmpty(meta.Title, meta.Desc, meta.Text)); title != "" {
					notices[i].Title = title
				}
			}
		}
	}
	return notices, nil
}

// PendingQuarantineNoticeCount returns the number of undismissed quarantine notices.
func (b *Backend) PendingQuarantineNoticeCount() int {
	if b == nil || b.requireDesktop() != nil || b.selfHeal == nil {
		return 0
	}
	return b.selfHeal.pendingQuarantineNoticeCount()
}

// DismissQuarantineNotice dismisses one quarantine notice from Tasks › 待处理
// without deleting or altering any quarantined files on disk.
func (b *Backend) DismissQuarantineNotice(id string) error {
	if b == nil {
		return nil
	}
	if err := b.requireDesktop(); err != nil {
		return err
	}
	if b.selfHeal == nil {
		return nil
	}
	removed, ok, err := b.selfHeal.dismissQuarantineNotice(id)
	if err != nil {
		return err
	}
	if ok && b.events != nil {
		b.events.PublishSite(EventQuarantineNoticesChanged, removed.Site, removed.ID)
	}
	return nil
}

// RevealQuarantineNoticeDir reveals the quarantined directory (or item directory
// fallback if the user already moved it) in the OS file manager.
func (b *Backend) RevealQuarantineNoticeDir(id string) error {
	if b == nil {
		return nil
	}
	if err := b.requireDesktop(); err != nil {
		return err
	}
	if b.selfHeal == nil || b.lib == nil || b.desktop == nil {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该隔离文件提醒"}
	}
	notice, ok := b.selfHeal.findQuarantineNotice(id)
	if !ok {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该隔离文件提醒"}
	}
	meta, found, err := b.lib.GetItemMetaOnly(notice.ItemKey)
	if err != nil {
		return err
	}
	if !found || strings.TrimSpace(meta.ItemDir) == "" {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该条目的本地文件夹"}
	}
	if err := library.RejectDirectoryLinks(meta.ItemDir); err != nil {
		return err
	}
	qDir := filepath.Join(meta.ItemDir, notice.QuarantineDir)
	if _, err := library.EnsureWithinRoot(meta.ItemDir, qDir); err != nil {
		return err
	}
	if info, sErr := os.Lstat(qDir); sErr == nil && info.IsDir() && !library.IsLinkLike(info.Mode()) {
		if err := library.RejectDirectoryLinks(qDir); err != nil {
			return err
		}
		return b.desktop.RevealPath(qDir)
	}
	return b.desktop.RevealPath(meta.ItemDir)
}
