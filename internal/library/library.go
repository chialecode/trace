package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/storage"
)

// RebuildReport summarizes the result of scanning <cache_dir> and rebuilding the SQLite index.
type RebuildReport struct {
	Changed         bool     `json:"changed,omitempty"`
	OfflineRoots    int      `json:"offlineRoots,omitempty"`
	Scanned         int      `json:"scanned"`
	Indexed         int      `json:"indexed"`
	MissingFiles    int      `json:"missingFiles"`
	CorruptBackedUp []string `json:"corruptBackedUp,omitempty"`
	// Removed lists indexed items whose item.json is gone (their folder was
	// deleted outside TRACE); they left the index in this scan.
	Removed []ChangedItem `json:"removed,omitempty"`
	// NewlyMissing lists items that were complete before this scan and now
	// lack files (deleted, emptied or changed outside TRACE).
	NewlyMissing []ChangedItem `json:"newlyMissing,omitempty"`
}

// ChangedItem is one library item a scan found changed on disk.
type ChangedItem struct {
	ItemKey string   `json:"itemKey"`
	Site    string   `json:"site"`
	Kind    string   `json:"kind"`
	Title   string   `json:"title"`
	ItemDir string   `json:"itemDir"`
	Files   []string `json:"files,omitempty"` // manifest paths that are missing or changed
}

// OpenOptions configures startup behavior when opening a library Store.
type OpenOptions struct {
	// ManifestFileName overrides the per-item manifest basename (default "item.json").
	// Watch-Later uses "wl-item.json" so RebuildIndex, transfer.Scan, and older TRACE
	// versions can never mistake Watch-Later items for Media Library items.
	ManifestFileName string
	// RootsFileName overrides the library-roots ledger basename in dataDir
	// (default "library-roots.json"). Watch-Later uses "watchlater-roots.json".
	RootsFileName string
	// PendingDeletesFileName overrides the pending-deletes ledger basename in dataDir
	// (default "pending-deletes.json"). Watch-Later uses "watchlater-pending-deletes.json".
	PendingDeletesFileName string
	// SchemaDBName overrides the database name reported in CheckSQLiteSchema errors
	// (default "library.db").
	SchemaDBName string
	// SchemaVersion overrides the maximum supported PRAGMA user_version checked on
	// open (0 uses CurrentSchemaVersion = 2).
	SchemaVersion int
	// SkipSchemaVersionStamp creates all Store tables/indexes without running
	// library.db's v1->v2 migration or stamping PRAGMA user_version (used when a
	// caller such as watchlater.db manages its own PRAGMA user_version).
	SkipSchemaVersionStamp bool
	// DeferPendingDeletes delays executing pending-deletes.json cleanup until
	// after index rebuild completes (e.g. when library.db was newly created or
	// recovered empty from corruption). The ledger is still validated on open so
	// a corrupt pending-deletes.json fails fast without being overwritten.
	DeferPendingDeletes bool
	// DeferSwapRecovery skips automatic swap recovery inside OpenWithOptions so
	// service.NewBackend can run coordinated startup recovery + one-time stock
	// self-heal holding download.Manager's item lock before downloader dispatch.
	DeferSwapRecovery bool
	// StageDirProtector optionally reports whether a ".trace-stage-*" directory
	// belongs to an active or paused download task and must never be modified or
	// removed by swap recovery (used for standalone startup recovery before
	// download.Manager attaches via SetStageDirProtector).
	StageDirProtector func(itemDir, stageDir string) bool
}

const (
	DefaultManifestFileName = "item.json"
	WatchLaterManifestName  = "wl-item.json"
	WatchLaterRootDirName   = "watchlater"
)

func normalizeSafeBasename(raw, fallback string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return fallback, nil
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\:\x00`) || filepath.Base(name) != name {
		return "", fmt.Errorf("library: invalid basename %q", raw)
	}
	if storage.IsTempName(name) {
		return "", fmt.Errorf("library: temporary basename %q is not allowed", raw)
	}
	return name, nil
}

func isAnyManifestFileName(rel string) bool {
	return strings.EqualFold(rel, DefaultManifestFileName) || strings.EqualFold(rel, WatchLaterManifestName)
}

type dirLockEntry struct {
	mu   sync.Mutex
	refs int
}

// writeItemJSONHook is an optional test-only hook invoked right before
// WriteJSONAtomic writes item.json on disk so concurrency tests can verify
// that slow disk fsync in one itemDir never blocks other itemDirs or readers.
var (
	writeItemJSONHookMu sync.Mutex
	writeItemJSONHook   func(itemJSONPath string)
)

// parseItemRowHook is an optional test-only hook invoked right before
// ParseItemMetadata decodes a scanned SQLite row in lock-free read paths so
// concurrency tests can verify that Store.mu is never held during JSON
// unmarshaling.
var (
	parseItemRowHookMu sync.Mutex
	parseItemRowHook   func(op string)
)

// rawScanRowIDChunkSize bounds how many contiguous library_items table rows a
// full-table or per-site bulk read inspects under a single Store.mu.RLock() so
// concurrent writers (such as live recording index-only checkpoints) never wait
// behind a long SQLite scan even on 20k+ item libraries.
const rawScanRowIDChunkSize = 2000

// chunkScanBoundaryHook is an optional test-only hook invoked between bounded
// rowid chunks after Store.mu.RUnlock() so concurrency tests can verify that
// multi-chunk scans yield the lock to concurrent writers between chunks.
var (
	chunkScanBoundaryHookMu sync.Mutex
	chunkScanBoundaryHook   func(op string, chunk int)
)

func loadChunkScanBoundaryHook() func(op string, chunk int) {
	chunkScanBoundaryHookMu.Lock()
	hook := chunkScanBoundaryHook
	chunkScanBoundaryHookMu.Unlock()
	return hook
}

func loadParseItemRowHook() func(op string) {
	parseItemRowHookMu.Lock()
	hook := parseItemRowHook
	parseItemRowHookMu.Unlock()
	return hook
}

// rawItemRow holds the raw SQLite columns scanned under Store.mu.RLock so the
// lock and SQLite cursor can be closed immediately before running
// ParseItemMetadata (json.Unmarshal) lock-free.
type rawItemRow struct {
	gridFile   string
	jsonData   string
	itemDir    string
	status     string
	totalBytes int64
	upAvail    int
	upHint     string
}

type rawKeyedItemRow struct {
	itemKey string
	rawID   string
	rawItemRow
}

func scanRawItemRows(rows *sql.Rows) ([]rawItemRow, error) {
	return scanGridRows(rows, false)
}
func scanGridRows(rows *sql.Rows, fileOrder bool) ([]rawItemRow, error) {
	var rawRows []rawItemRow
	for rows.Next() {
		var r rawItemRow
		dest := []any{&r.jsonData, &r.itemDir, &r.status, &r.totalBytes, &r.upAvail, &r.upHint}
		if fileOrder {
			dest = append(dest, &r.gridFile)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		rawRows = append(rawRows, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return rawRows, nil
}

func decodeRawItemRow(r rawItemRow, op string, hook func(string)) (ItemMetadata, error) {
	if hook != nil {
		hook(op)
	}
	meta, err := ParseItemMetadata([]byte(r.jsonData))
	if err != nil {
		return ItemMetadata{}, err
	}
	applyRowRuntimeFields(&meta, r.itemDir, r.status, r.totalBytes, r.upAvail, r.upHint)
	return meta, nil
}

func (s *Store) rawScanChunkSize() int {
	if s != nil && s.rawScanChunkOverride > 0 {
		return s.rawScanChunkOverride
	}
	return rawScanRowIDChunkSize
}

// nextRowIDChunkLocked resolves the next bounded [nextRowID, chunkEnd] window
// of library_items rowids under s.mu.RLock().
func (s *Store) nextRowIDChunkLocked(hasCursor bool, cursor, chunkSize int64) (nextRowID, chunkEnd int64, ok, done bool, err error) {
	if hasCursor {
		err = s.db.QueryRow(
			`SELECT rowid FROM library_items WHERE rowid > ? ORDER BY rowid ASC LIMIT 1`,
			cursor,
		).Scan(&nextRowID)
	} else {
		err = s.db.QueryRow(
			`SELECT rowid FROM library_items ORDER BY rowid ASC LIMIT 1`,
		).Scan(&nextRowID)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, false, true, nil
		}
		return 0, 0, false, false, err
	}
	var maxRowID int64
	if err = s.db.QueryRow(
		`SELECT rowid FROM library_items ORDER BY rowid DESC LIMIT 1`,
	).Scan(&maxRowID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, false, true, nil
		}
		return 0, 0, false, false, err
	}
	if maxRowID < nextRowID {
		return 0, 0, false, true, nil
	}
	chunkEnd = maxRowID
	done = true
	if nextRowID <= math.MaxInt64-chunkSize {
		if limitEnd := nextRowID + chunkSize - 1; limitEnd < maxRowID {
			chunkEnd = limitEnd
			done = false
		}
	}
	return nextRowID, chunkEnd, true, done, nil
}

// readCatalogFingerprint captures the current catalog-level state of
// library_items under a brief s.mu.RLock() so cached aggregate queries
// (Statistics, CountCachedWorks) stay valid across live index-only progress
// checkpoints while immediately invalidating on catalog writes, external
// SQLite writes, direct SQL inserts/deletes, or schema loss.
func (s *Store) readCatalogFingerprint() (catalogFingerprint, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.readCatalogFingerprintLocked()
}

func (s *Store) readCatalogFingerprintLocked() (catalogFingerprint, error) {
	fp := catalogFingerprint{catalogSeq: s.catalogSeq}
	if err := s.db.QueryRow(`PRAGMA data_version`).Scan(&fp.dataVersion); err != nil {
		return catalogFingerprint{}, err
	}
	if err := s.db.QueryRow(`
		SELECT (SELECT COUNT(*) FROM library_items),
		       COALESCE((SELECT MAX(rowid) FROM library_items), 0)
	`).Scan(&fp.rowCount, &fp.maxRowID); err != nil {
		return catalogFingerprint{}, err
	}
	return fp, nil
}

// scanRawItemRowsChunked scans library_items rows matching whereSQL in bounded
// contiguous rowid windows, closing rows and releasing Store.mu.RLock() after
// every window so concurrent writers (e.g. live SaveRecordingCheckpointIndexOnly)
// never stall behind large SQLite scans. It also reports allowMovedFiles read
// under lock and whether more than one chunk was needed (so callers can
// deduplicate any rare delete+reinsert across chunk boundaries).
func (s *Store) scanRawItemRowsChunked(op, whereSQL string, args []any) (rawRows []rawItemRow, allowMoved bool, multiChunk bool, err error) {
	chunkSize := int64(s.rawScanChunkSize())
	var chunkQuery string
	if strings.TrimSpace(whereSQL) != "" {
		chunkQuery = `SELECT json_data, item_dir, status, total_bytes, upgrade_available, upgrade_hint
			FROM library_items
			WHERE rowid >= ? AND rowid <= ? AND (` + whereSQL + `)
			ORDER BY rowid ASC`
	} else {
		chunkQuery = `SELECT json_data, item_dir, status, total_bytes, upgrade_available, upgrade_hint
			FROM library_items
			WHERE rowid >= ? AND rowid <= ?
			ORDER BY rowid ASC`
	}
	chunkArgs := make([]any, 2+len(args))
	copy(chunkArgs[2:], args)
	boundaryHook := loadChunkScanBoundaryHook()

	var cursor int64
	hasCursor := false
	chunkIdx := 0
	for {
		s.mu.RLock()
		if chunkIdx == 0 {
			allowMoved = s.allowMovedFiles
		}
		nextRowID, chunkEnd, hasChunk, done, cErr := s.nextRowIDChunkLocked(hasCursor, cursor, chunkSize)
		if cErr != nil {
			s.mu.RUnlock()
			return nil, allowMoved, multiChunk, cErr
		}
		if !hasChunk {
			s.mu.RUnlock()
			break
		}

		chunkArgs[0] = nextRowID
		chunkArgs[1] = chunkEnd
		rows, qErr := s.db.Query(chunkQuery, chunkArgs...)
		if qErr != nil {
			s.mu.RUnlock()
			return nil, allowMoved, multiChunk, qErr
		}
		var scanErr error
		for rows.Next() {
			var r rawItemRow
			if sErr := rows.Scan(&r.jsonData, &r.itemDir, &r.status, &r.totalBytes, &r.upAvail, &r.upHint); sErr != nil {
				scanErr = sErr
				break
			}
			rawRows = append(rawRows, r)
		}
		if scanErr == nil {
			scanErr = rows.Err()
		}
		_ = rows.Close()
		s.mu.RUnlock()
		if scanErr != nil {
			return nil, allowMoved, multiChunk, scanErr
		}

		chunkIdx++
		cursor = chunkEnd
		hasCursor = true
		if done {
			break
		}
		multiChunk = true
		if boundaryHook != nil {
			boundaryHook(op, chunkIdx)
		}
	}
	return rawRows, allowMoved, multiChunk, nil
}

func decodeRawItemRowsSkipInvalid(rawRows []rawItemRow, op string, dedup bool) []ItemMetadata {
	if len(rawRows) == 0 {
		return nil
	}
	hook := loadParseItemRowHook()
	out := make([]ItemMetadata, 0, len(rawRows))
	var seenIdx map[string]int
	if dedup {
		seenIdx = make(map[string]int, len(rawRows))
	}
	for i := range rawRows {
		meta, err := decodeRawItemRow(rawRows[i], op, hook)
		rawRows[i].jsonData = ""
		if err != nil {
			continue
		}
		if dedup {
			if prev, exists := seenIdx[meta.ItemKey]; exists {
				out[prev] = meta
				continue
			}
			seenIdx[meta.ItemKey] = len(out)
		}
		out = append(out, meta)
	}
	return out
}

type catalogFingerprint struct {
	catalogSeq  uint64
	dataVersion int64
	rowCount    int64
	maxRowID    int64
}

type statsSingleflight struct {
	startFP catalogFingerprint
	done    chan struct{}
	res     Statistics
	err     error
}

type worksCountSingleflight struct {
	startFP catalogFingerprint
	done    chan struct{}
	res     map[string]int
	err     error
}

// Store manages the local cache library (item.json files + SQLite index + unified feed).
type Store struct {
	rebuildMu              sync.Mutex
	refreshCache           map[string]refreshStamp // protected by rebuildMu
	mu                     sync.RWMutex
	dirLocksMu             sync.Mutex
	dirLocks               map[string]*dirLockEntry
	mutationSeq            uint64
	catalogSeq             uint64
	aggCacheMu             sync.Mutex
	statsCacheValid        bool
	statsCacheFP           catalogFingerprint
	statsCache             Statistics
	statsFlight            *statsSingleflight
	worksCountValid        bool
	worksCountFP           catalogFingerprint
	worksCountCache        map[string]int
	worksCountFlight       *worksCountSingleflight
	db                     *sql.DB
	cacheDir               string
	dataDir                string
	extraRoots             []string
	rootsFilePath          string
	pendingDeletesPath     string
	manifestFile           string
	schemaDBName           string
	schemaVersion          int
	skipSchemaVersionStamp bool
	pendingDeletesDeferred bool
	node                   *ItemNode
	onSaved                []func(ItemMetadata)
	onDeleted              []func(ItemMetadata, bool)
	onRebuildWalk          func()
	rawScanChunkOverride   int
	allowMovedFiles        bool
	deferSwapRecovery      bool
	itemLocker             func(itemKey string) (unlock func(), err error)
	stageDirProtector      func(itemDir, stageDir string) bool
}

// Open initializes the library SQLite schema in db and sets the active cacheDir.
func Open(db *sql.DB, cacheDir string) (*Store, error) {
	return OpenWithDataDir(db, cacheDir, "")
}

// OpenWithDataDir initializes the library Store with an explicit dataDir for library-roots.json and pending-deletes.json.
func OpenWithDataDir(db *sql.DB, cacheDir, dataDir string) (*Store, error) {
	return OpenWithOptions(db, cacheDir, dataDir, OpenOptions{})
}

// OpenWithOptions initializes the library Store with an explicit dataDir and startup options.
func OpenWithOptions(db *sql.DB, cacheDir, dataDir string, opts OpenOptions) (*Store, error) {
	manifestName, err := normalizeSafeBasename(opts.ManifestFileName, DefaultManifestFileName)
	if err != nil {
		return nil, err
	}
	rootsName, err := normalizeSafeBasename(opts.RootsFileName, "library-roots.json")
	if err != nil {
		return nil, err
	}
	pendingName, err := normalizeSafeBasename(opts.PendingDeletesFileName, "pending-deletes.json")
	if err != nil {
		return nil, err
	}
	schemaDBName := strings.TrimSpace(opts.SchemaDBName)
	if schemaDBName == "" {
		schemaDBName = "library.db"
	}
	schemaVer := opts.SchemaVersion
	if schemaVer <= 0 {
		schemaVer = CurrentSchemaVersion
	}
	cleanCache := filepath.Clean(cacheDir)
	cleanData := filepath.Clean(dataDir)
	if dataDir == "" {
		cleanData = filepath.Dir(cleanCache)
	}
	s := &Store{
		db:                     db,
		cacheDir:               cleanCache,
		dataDir:                cleanData,
		rootsFilePath:          filepath.Join(cleanData, rootsName),
		pendingDeletesPath:     filepath.Join(cleanData, pendingName),
		manifestFile:           manifestName,
		schemaDBName:           schemaDBName,
		schemaVersion:          schemaVer,
		skipSchemaVersionStamp: opts.SkipSchemaVersionStamp,
		pendingDeletesDeferred: opts.DeferPendingDeletes,
		deferSwapRecovery:      opts.DeferSwapRecovery,
		stageDirProtector:      opts.StageDirProtector,
	}
	if err := s.initSchema(); err != nil {
		return nil, err
	}
	if err := s.loadRootsLocked(); err != nil {
		return nil, err
	}
	if err := s.saveRootsLocked(); err != nil {
		return nil, err
	}
	if s.pendingDeletesDeferred {
		if _, err := s.readPendingDeletesLocked(); err != nil {
			return nil, err
		}
	} else {
		if err := s.cleanupPendingDeletesLocked(); err != nil {
			return nil, err
		}
	}
	if !opts.DeferSwapRecovery {
		if err := s.recoverInterruptedSwapsLocked(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// ManifestFileName returns the per-item manifest filename used by this Store
// ("item.json" by default, or "wl-item.json" for Watch-Later).
func (s *Store) ManifestFileName() string {
	if s == nil || strings.TrimSpace(s.manifestFile) == "" {
		return DefaultManifestFileName
	}
	return s.manifestFile
}

// SetDeferSwapRecovery controls whether RebuildIndex defers interrupted swap
// recovery (used by service.NewBackend until startup self-heal finishes).
func (s *Store) SetDeferSwapRecovery(deferRecovery bool) {
	s.mu.Lock()
	s.deferSwapRecovery = deferRecovery
	s.mu.Unlock()
}

// SetItemLocker wires the downloader's per-item lock into Store so RebuildIndex
// swap recovery never races with an active swap on the same item.
func (s *Store) SetItemLocker(fn func(itemKey string) (unlock func(), err error)) {
	s.mu.Lock()
	s.itemLocker = fn
	s.mu.Unlock()
}

// SetStageDirProtector registers a predicate that reports whether a
// ".trace-stage-*" directory belongs to an active or paused download task and
// must never be deleted or modified by swap recovery.
func (s *Store) SetStageDirProtector(fn func(itemDir, stageDir string) bool) {
	s.mu.Lock()
	s.stageDirProtector = fn
	s.mu.Unlock()
}

// SetAllowMovedFiles configures remote/export mode (remote.md §6.1), where
// uploaded files may be moved or deleted from the export folder without
// demoting saved or queried items to missing_files. Default is false.
func (s *Store) SetAllowMovedFiles(allow bool) {
	s.mu.Lock()
	s.allowMovedFiles = allow
	s.mu.Unlock()
}

// AllowMovedFiles reports whether remote/export allow-moved-files mode is active.
func (s *Store) AllowMovedFiles() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.allowMovedFiles
}

// LibraryRoots returns all registered library root folders (active cacheDir first).
func (s *Store) LibraryRoots() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.allRootsLocked()
}

// MutationSeq returns the monotonic counter incremented on every committed
// item, index, root, or feed mutation in this Store.
func (s *Store) MutationSeq() uint64 {
	s.mu.RLock()
	seq := s.mutationSeq
	s.mu.RUnlock()
	return seq
}

func (s *Store) loadRootsLocked() error {
	if s.rootsFilePath == "" {
		return nil
	}
	raw, err := os.ReadFile(s.rootsFilePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var payload struct {
		Roots []string `json:"roots"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		_, backupErr := storage.BackupCorruptFile(s.rootsFilePath)
		return backupErr
	}
	seen := make(map[string]bool)
	s.extraRoots = nil
	for _, r := range payload.Roots {
		clean := filepath.Clean(strings.TrimSpace(r))
		if clean == "" || clean == "." {
			continue
		}
		k := pathKey(clean)
		if !seen[k] {
			seen[k] = true
			s.extraRoots = append(s.extraRoots, clean)
		}
	}
	return nil
}

func (s *Store) saveRootsLocked() error {
	if s.rootsFilePath == "" {
		return nil
	}
	payload := struct {
		Version int      `json:"version"`
		Roots   []string `json:"roots"`
	}{
		Version: 1,
		Roots:   s.allRootsLocked(),
	}
	return storage.WriteJSONAtomic(s.rootsFilePath, payload, 0o600)
}

func (s *Store) allRootsLocked() []string {
	seen := make(map[string]bool)
	var out []string
	add := func(r string) {
		clean := filepath.Clean(strings.TrimSpace(r))
		if clean == "" || clean == "." {
			return
		}
		key := pathKey(clean)
		if !seen[key] {
			seen[key] = true
			out = append(out, clean)
		}
	}
	add(s.cacheDir)
	for _, r := range s.extraRoots {
		add(r)
	}
	return out
}

// CacheDir returns the current root cache directory.
func (s *Store) CacheDir() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cacheDir
}

// SetCacheDir updates the active cache directory in memory and records it in library-roots.json.
func (s *Store) SetCacheDir(dir string) error {
	return s.ChangeCacheDir(dir, nil)
}

// SaveItem writes item.json atomically into itemDir, verifies referenced media files, and indexes it in SQLite.
// Disk SHA-256 verification runs outside s.mu.Lock() so large media files never
// block concurrent live checkpoints or UI library queries.
func (s *Store) SaveItem(itemDir string, meta ItemMetadata) (ItemMetadata, error) {
	return s.saveItem(itemDir, meta, true)
}

// SaveItemMetadataOnly writes updated item.json metadata (e.g. text/links normalization)
// and updates the SQLite index without touching media files or re-hashing large files.
// It still verifies ownership, regular-file safety, and exact byte sizes.
func (s *Store) SaveItemMetadataOnly(itemDir string, meta ItemMetadata) (ItemMetadata, error) {
	return s.saveItem(itemDir, meta, false)
}

func normalizeItemMetadataForSave(itemDir string, meta ItemMetadata) ItemMetadata {
	if meta.Version <= 0 {
		meta.Version = 1
	}
	if meta.Site == "" {
		meta.Site = "bilibili"
	}
	if meta.Site == "douyin" && strings.EqualFold(meta.Kind, "note") {
		meta.Kind = "dynamic"
	}
	meta.RawID = NormalizeRawID(meta.Kind, meta.ID)
	if meta.Site == "weibo" && meta.Kind == "video" {
		meta.RawID = strings.ReplaceAll(meta.RawID, ":", "_")
	}
	meta.ItemKey = CanonicalItemKey(meta.Site, meta.Kind, meta.RawID)
	SanitizeItemMetadata(&meta)
	if meta.CachedAt == "" {
		meta.CachedAt = time.Now().UTC().Format(time.RFC3339)
	}
	meta.ItemDir = filepath.Clean(itemDir)
	return meta
}

func applyVerifiedStatus(meta *ItemMetadata, missing bool, totalBytes int64) {
	meta.TotalBytes = totalBytes
	if missing && meta.Status != "recording" && meta.Status != "failed" && meta.Status != "partial" {
		meta.Status = "missing_files"
	} else if meta.Status == "" || (meta.Status == "missing_files" && !missing) {
		meta.Status = "complete"
	}
}

func hasMediaSHA256(media []MediaFile) bool {
	for _, m := range media {
		if strings.TrimSpace(m.SHA256) != "" {
			return true
		}
	}
	return false
}

func (s *Store) lockItemDir(itemDir string) func() {
	key := pathKey(filepath.Clean(strings.TrimSpace(itemDir)))
	if key == "" || key == "." {
		return func() {}
	}
	s.dirLocksMu.Lock()
	if s.dirLocks == nil {
		s.dirLocks = make(map[string]*dirLockEntry)
	}
	entry, ok := s.dirLocks[key]
	if !ok {
		entry = &dirLockEntry{}
		s.dirLocks[key] = entry
	}
	entry.refs++
	s.dirLocksMu.Unlock()

	entry.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			entry.mu.Unlock()
			s.dirLocksMu.Lock()
			entry.refs--
			if entry.refs == 0 && s.dirLocks[key] == entry {
				delete(s.dirLocks, key)
			}
			s.dirLocksMu.Unlock()
		})
	}
}

func (s *Store) lockItemDirs(dirs []string) func() {
	if len(dirs) == 0 {
		return func() {}
	}
	seen := make(map[string]struct{}, len(dirs))
	keys := make([]string, 0, len(dirs))
	byKey := make(map[string]string, len(dirs))
	for _, d := range dirs {
		clean := filepath.Clean(strings.TrimSpace(d))
		k := pathKey(clean)
		if k == "" || k == "." {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		keys = append(keys, k)
		byKey[k] = clean
	}
	sort.Strings(keys)
	unlocks := make([]func(), 0, len(keys))
	for _, k := range keys {
		unlocks = append(unlocks, s.lockItemDir(byKey[k]))
	}
	return func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
}

func (s *Store) isItemDirLocked(itemDir string) bool {
	key := pathKey(filepath.Clean(strings.TrimSpace(itemDir)))
	if key == "" || key == "." {
		return false
	}
	s.dirLocksMu.Lock()
	_, busy := s.dirLocks[key]
	s.dirLocksMu.Unlock()
	return busy
}

func applyIndexedRuntimeFields(dst *ItemMetadata, indexed ItemMetadata) {
	dst.ItemDir = indexed.ItemDir
	dst.Status = indexed.Status
	dst.TotalBytes = indexed.TotalBytes
	dst.UpgradeAvailable = indexed.UpgradeAvailable
	dst.UpgradeHint = indexed.UpgradeHint
}

func applyRowRuntimeFields(meta *ItemMetadata, itemDir, status string, totalBytes int64, upAvail int, upHint string) {
	meta.ItemDir = itemDir
	meta.Status = status
	meta.TotalBytes = totalBytes
	meta.UpgradeAvailable = upAvail == 1
	meta.UpgradeHint = upHint
}

// withItemDirLock resolves itemKey's indexed ItemDir and invokes fn while
// holding ONLY the per-itemDir lock (strictly outside global s.mu, retrying if
// itemKey's ItemDir changed before acquiring entry.mu). Used for disk-only item
// operations (such as RemoveItemFile / RemoveEmptyItemFolders) that must
// serialize per itemDir without blocking Store.mu.
func (s *Store) withItemDirLock(itemKey string, fn func(meta ItemMetadata, ok bool, roots []string) error) error {
	for {
		s.mu.RLock()
		meta, ok, err := s.getItemLocked(itemKey)
		roots := s.allRootsLocked()
		s.mu.RUnlock()
		if err != nil {
			return err
		}
		if !ok || strings.TrimSpace(meta.ItemDir) == "" {
			return fn(meta, ok, roots)
		}
		lockedDir := filepath.Clean(meta.ItemDir)
		unlockDir := s.lockItemDir(lockedDir)

		s.mu.RLock()
		curMeta, curOK, curErr := s.getItemLocked(itemKey)
		curRoots := s.allRootsLocked()
		s.mu.RUnlock()
		if curErr != nil {
			unlockDir()
			return curErr
		}
		if curOK && strings.TrimSpace(curMeta.ItemDir) != "" && pathKey(curMeta.ItemDir) != pathKey(lockedDir) {
			unlockDir()
			continue
		}
		fnErr := fn(curMeta, curOK, curRoots)
		unlockDir()
		return fnErr
	}
}

type manifestCommitAction int

const (
	manifestCommitSkip manifestCommitAction = iota
	manifestCommitIndexOnly
	manifestCommitDiskAndIndex
)

var (
	errManifestRetry = errors.New("library: retry manifest mutation")
	errManifestSkip  = errors.New("library: skip manifest mutation")
)

type manifestMutateOptions struct {
	// TargetDir, when non-empty, locks this exact directory (used by saveItem
	// and rebuildIndex where the caller already has the authoritative target
	// itemDir, including brand-new or migrated directories). When empty,
	// mutateItemManifest resolves itemKey's indexed ItemDir and retries if
	// ItemDir changes before acquiring entry.mu.
	TargetDir string
	// RequireIndexed aborts as a no-op if itemKey is not currently indexed in
	// SQLite (or disappears / changes ItemDir before commit).
	RequireIndexed bool
	// LoadDiskManifest reads and parses item.json from the locked itemDir
	// outside s.mu, preserving indexed runtime fields when indexed.
	LoadDiskManifest bool
	// MaxAttempts bounds retries triggered by errManifestRetry (default 1).
	MaxAttempts int
	// VerifyCommitLocked optionally runs inside the final short s.mu.Lock()
	// right before upsertItemRowLocked. Returning errManifestRetry retries the
	// attempt; returning errManifestSkip aborts without mutating SQLite.
	VerifyCommitLocked func(attempt int, snap manifestStoreSnapshot) error
}

type manifestStoreSnapshot struct {
	Indexed         ItemMetadata
	HasIndexed      bool
	AllowMovedFiles bool
	Node            *ItemNode
	MutationSeq     uint64
}

type manifestMutateState struct {
	Store       manifestStoreSnapshot
	ItemDir     string
	Disk        ItemMetadata
	HasDisk     bool
	DiskMissing bool
}

func (s *Store) snapshotForMutationLocked(itemKey string, loadIndexed bool) (manifestStoreSnapshot, error) {
	snap := manifestStoreSnapshot{
		AllowMovedFiles: s.allowMovedFiles,
		MutationSeq:     s.mutationSeq,
	}
	if s.node != nil {
		n := *s.node
		snap.Node = &n
	}
	if loadIndexed {
		meta, ok, err := s.getItemLocked(itemKey)
		if err != nil {
			return manifestStoreSnapshot{}, err
		}
		snap.Indexed = meta
		snap.HasIndexed = ok
	}
	return snap, nil
}

func (s *Store) lockItemDirForMutation(itemKey, targetDir string, loadIndexed, requireIndexed bool) (string, func(), manifestStoreSnapshot, bool, error) {
	if cleanTarget := filepath.Clean(strings.TrimSpace(targetDir)); strings.TrimSpace(targetDir) != "" && cleanTarget != "." {
		unlock := s.lockItemDir(cleanTarget)
		s.mu.RLock()
		snap, err := s.snapshotForMutationLocked(itemKey, loadIndexed)
		s.mu.RUnlock()
		if err != nil {
			unlock()
			return "", nil, manifestStoreSnapshot{}, false, err
		}
		if requireIndexed && !snap.HasIndexed {
			unlock()
			return "", nil, snap, false, nil
		}
		return cleanTarget, unlock, snap, true, nil
	}

	for {
		s.mu.RLock()
		meta, ok, err := s.getItemLocked(itemKey)
		s.mu.RUnlock()
		if err != nil {
			return "", nil, manifestStoreSnapshot{}, false, err
		}
		if !ok || strings.TrimSpace(meta.ItemDir) == "" {
			return "", nil, manifestStoreSnapshot{}, false, nil
		}
		lockedDir := filepath.Clean(meta.ItemDir)
		unlock := s.lockItemDir(lockedDir)

		s.mu.RLock()
		snap, err := s.snapshotForMutationLocked(itemKey, true)
		s.mu.RUnlock()
		if err != nil {
			unlock()
			return "", nil, manifestStoreSnapshot{}, false, err
		}
		if !snap.HasIndexed || strings.TrimSpace(snap.Indexed.ItemDir) == "" {
			unlock()
			return "", nil, snap, false, nil
		}
		if pathKey(snap.Indexed.ItemDir) != pathKey(lockedDir) {
			unlock()
			continue
		}
		return lockedDir, unlock, snap, true, nil
	}
}

// mutateItemManifest is Store's single non-blocking manifest-commit path.
// It enforces the strict lock hierarchy (entry.mu -> s.mu -> dirLocksMu) and
// guarantees that disk reads, verification, and storage.WriteJSONAtomic
// (HDD f.Sync()) always execute outside global s.mu:
//
//	per-itemDir lock -> disk read / mutate / WriteJSONAtomic (outside s.mu)
//	-> short s.mu.Lock() for SQLite upsert + mutationSeq++ -> unlock s.mu
//	-> unlock itemDir -> onSaved callbacks
func preserveRealAuthorFromDisk(dst *ItemMetadata, prev ItemMetadata) {
	if dst == nil || dst.IsArchivedSnapshot() {
		return
	}
	dstSite, dstUID := NormalizeAuthorUID(dst.Site, dst.Author.UID, dst.Author.Mid)
	prevSite, prevUID := NormalizeAuthorUID(prev.Site, prev.Author.UID, prev.Author.Mid)
	if dstSite != prevSite || dstUID == "" || dstUID != prevUID {
		return
	}
	if IsPlaceholderAuthorName(dst.Site, dst.Author.UID, dst.Author.Mid, dst.Author.Name) &&
		!IsPlaceholderAuthorName(prev.Site, prev.Author.UID, prev.Author.Mid, prev.Author.Name) {
		dst.Author.Name = prev.Author.Name
	}
	if strings.TrimSpace(dst.Author.Face) == "" && strings.TrimSpace(prev.Author.Face) != "" {
		dst.Author.Face = prev.Author.Face
	}
}

func (s *Store) mutateItemManifest(
	itemKey string,
	opts manifestMutateOptions,
	mutateFn func(attempt int, state manifestMutateState) (ItemMetadata, manifestCommitAction, error),
) (ItemMetadata, bool, error) {
	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}
	loadIndexed := opts.RequireIndexed || strings.TrimSpace(opts.TargetDir) == ""

	itemDir, unlockDir, snap, proceed, err := s.lockItemDirForMutation(itemKey, opts.TargetDir, loadIndexed, opts.RequireIndexed)
	if err != nil || !proceed {
		return ItemMetadata{}, false, err
	}
	defer unlockDir()

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			s.mu.RLock()
			snap, err = s.snapshotForMutationLocked(itemKey, loadIndexed)
			s.mu.RUnlock()
			if err != nil {
				return ItemMetadata{}, false, err
			}
			if opts.RequireIndexed && (!snap.HasIndexed || pathKey(snap.Indexed.ItemDir) != pathKey(itemDir)) {
				return ItemMetadata{}, false, nil
			}
		}

		state := manifestMutateState{
			Store:   snap,
			ItemDir: itemDir,
		}
		if opts.LoadDiskManifest {
			itemJSONPath := filepath.Join(itemDir, s.ManifestFileName())
			raw, rErr := os.ReadFile(itemJSONPath)
			if rErr == nil {
				if diskMeta, pErr := ParseItemMetadata(raw); pErr == nil {
					if snap.HasIndexed {
						applyIndexedRuntimeFields(&diskMeta, snap.Indexed)
					} else {
						diskMeta.ItemDir = itemDir
					}
					state.Disk = diskMeta
					state.HasDisk = true
				}
			} else if os.IsNotExist(rErr) {
				state.DiskMissing = true
			} else {
				return ItemMetadata{}, false, rErr
			}
		}

		updated, action, mErr := mutateFn(attempt, state)
		if errors.Is(mErr, errManifestRetry) {
			continue
		}
		if errors.Is(mErr, errManifestSkip) {
			return ItemMetadata{}, false, nil
		}
		if mErr != nil {
			return ItemMetadata{}, false, mErr
		}
		if action == manifestCommitSkip {
			return ItemMetadata{}, false, nil
		}

		if action == manifestCommitDiskAndIndex {
			manifestName := s.ManifestFileName()
			if opts.LoadDiskManifest {
				if !state.DiskMissing && (!state.HasDisk || state.Disk.ItemKey != updated.ItemKey) {
					return ItemMetadata{}, false, fmt.Errorf("library: 目标清单无法确认归属，原文件已保留")
				}
				if err := writeItemManifestAtomicWithName(updated, manifestName); err != nil {
					return ItemMetadata{}, false, err
				}
			} else if err := writeItemManifestToDiskWithName(updated, manifestName); err != nil {
				return ItemMetadata{}, false, err
			}
		}

		s.mu.Lock()
		if opts.RequireIndexed {
			curMeta, curOK, curErr := s.getItemLocked(itemKey)
			if curErr != nil {
				s.mu.Unlock()
				return ItemMetadata{}, false, curErr
			}
			if !curOK || strings.TrimSpace(curMeta.ItemDir) == "" || pathKey(curMeta.ItemDir) != pathKey(itemDir) {
				s.mu.Unlock()
				return ItemMetadata{}, false, nil
			}
		}
		if opts.VerifyCommitLocked != nil {
			vErr := opts.VerifyCommitLocked(attempt, snap)
			if errors.Is(vErr, errManifestRetry) {
				s.mu.Unlock()
				continue
			}
			if errors.Is(vErr, errManifestSkip) {
				s.mu.Unlock()
				return ItemMetadata{}, false, nil
			}
			if vErr != nil {
				s.mu.Unlock()
				return ItemMetadata{}, false, vErr
			}
		}
		if updated.Kind == "live" && updated.Status == "recording" && updated.Live != nil {
			if curIndexed, curOK, curErr := s.getItemLocked(updated.ItemKey); curErr == nil && curOK {
				preserveNewerLiveCheckpoint(&updated, curIndexed)
			}
		}
		if err := s.upsertItemRowLocked(updated); err != nil {
			s.mu.Unlock()
			return ItemMetadata{}, false, err
		}
		s.mutationSeq++
		s.catalogSeq++
		callbacks := slices.Clone(s.onSaved)
		s.mu.Unlock()

		// Release the per-itemDir lock before invoking onSaved callbacks so
		// listeners can safely inspect Store or take their own locks.
		unlockDir()
		for _, fn := range callbacks {
			fn(updated)
		}
		return updated, true, nil
	}

	return ItemMetadata{}, false, nil
}

// LiveStagingRef captures one live library item's identity, directory, and
// pending part filenames read consistently under a single Store.RLock.
type LiveStagingRef struct {
	ItemKey      string
	ItemDir      string
	PendingParts []string
	PendingFile  string
}

// ListLiveStagingRefs returns all indexed live items' staging references
// (ItemKey, ItemDir, PendingParts, Live.PendingFile) scanned in a single
// lock-held SQLite query with zero OFFSET pagination drift, with JSON parsing
// performed lock-free after Store.mu.RLock is released.
func (s *Store) ListLiveStagingRefs() ([]LiveStagingRef, error) {
	type rawStagingRow struct {
		itemKey  string
		itemDir  string
		jsonData string
	}

	s.mu.RLock()
	rows, err := s.db.Query(`SELECT item_key, item_dir, json_data FROM library_items WHERE kind = 'live'`)
	if err != nil {
		s.mu.RUnlock()
		return nil, err
	}
	var rawRows []rawStagingRow
	var scanErr error
	for rows.Next() {
		var r rawStagingRow
		if err := rows.Scan(&r.itemKey, &r.itemDir, &r.jsonData); err != nil {
			scanErr = err
			break
		}
		rawRows = append(rawRows, r)
	}
	if scanErr == nil {
		scanErr = rows.Err()
	}
	_ = rows.Close()
	s.mu.RUnlock()
	if scanErr != nil {
		return nil, scanErr
	}
	if len(rawRows) == 0 {
		return nil, nil
	}

	hook := loadParseItemRowHook()
	out := make([]LiveStagingRef, 0, len(rawRows))
	for i := range rawRows {
		r := rawRows[i]
		rawRows[i].jsonData = ""
		ref := LiveStagingRef{
			ItemKey: r.itemKey,
			ItemDir: r.itemDir,
		}
		if strings.TrimSpace(r.jsonData) != "" {
			if hook != nil {
				hook("ListLiveStagingRefs")
			}
			if meta, pErr := ParseItemMetadata([]byte(r.jsonData)); pErr == nil {
				if meta.ItemKey != "" {
					ref.ItemKey = meta.ItemKey
				}
				if len(meta.PendingParts) > 0 {
					ref.PendingParts = append([]string(nil), meta.PendingParts...)
				}
				if meta.Live != nil && strings.TrimSpace(meta.Live.PendingFile) != "" {
					ref.PendingFile = strings.TrimSpace(meta.Live.PendingFile)
				}
			}
		}
		out = append(out, ref)
	}
	return out, nil
}

func (s *Store) saveItem(itemDir string, meta ItemMetadata, checkHash bool) (ItemMetadata, error) {
	baseMeta := normalizeItemMetadataForSave(itemDir, meta)
	origMedia := slices.Clone(baseMeta.Media)
	needsHash := checkHash && hasMediaSHA256(origMedia)

	const maxAttempts = 2
	saved, committed, err := s.mutateItemManifest(baseMeta.ItemKey, manifestMutateOptions{
		TargetDir:        baseMeta.ItemDir,
		LoadDiskManifest: true,
		MaxAttempts:      maxAttempts,
		VerifyCommitLocked: func(attempt int, snap manifestStoreSnapshot) error {
			if s.allowMovedFiles != snap.AllowMovedFiles && attempt+1 < maxAttempts {
				return errManifestRetry
			}
			return nil
		},
	}, func(attempt int, state manifestMutateState) (ItemMetadata, manifestCommitAction, error) {
		if !state.DiskMissing && (!state.HasDisk || state.Disk.ItemKey != baseMeta.ItemKey) {
			return ItemMetadata{}, manifestCommitSkip, fmt.Errorf("library: 目标清单无法确认归属，原文件已保留")
		}

		work := baseMeta
		work.Media = slices.Clone(origMedia)
		if state.HasDisk {
			preserveRealAuthorFromDisk(&work, state.Disk)
		}

		if state.Store.AllowMovedFiles {
			work.TotalBytes = sumItemBytesAllowMoved(work.ItemDir, &work)
			if work.Status == "" {
				work.Status = "complete"
			}
		} else if needsHash {
			hashWork := work
			hashWork.Media = slices.Clone(origMedia)
			_, _, hashSnaps := verifyItemFilesWithSnaps(hashWork.ItemDir, &hashWork, true)

			statMissing, statBytes, drifted := verifyItemFilesAgainstSnaps(work.ItemDir, &work, hashSnaps)
			if drifted {
				if attempt+1 < maxAttempts {
					return ItemMetadata{}, manifestCommitSkip, errManifestRetry
				}
				statMissing = true
			}
			applyVerifiedStatus(&work, statMissing, statBytes)
		} else {
			missing, totalBytes := verifyItemFiles(work.ItemDir, &work, false)
			applyVerifiedStatus(&work, missing, totalBytes)
		}

		if work.CachedBy == nil && state.Store.Node != nil {
			work.CachedBy = state.Store.Node
		}

		return work, manifestCommitDiskAndIndex, nil
	})
	if err != nil {
		return ItemMetadata{}, err
	}
	if !committed {
		return ItemMetadata{}, fmt.Errorf("library: 保存条目校验重试超限")
	}
	return saved, nil
}

func writeItemManifestToDisk(meta ItemMetadata) error {
	return writeItemManifestToDiskWithName(meta, DefaultManifestFileName)
}

func writeItemManifestToDiskWithName(meta ItemMetadata, manifestName string) error {
	if strings.TrimSpace(manifestName) == "" {
		manifestName = DefaultManifestFileName
	}
	itemJSONPath := filepath.Join(meta.ItemDir, manifestName)
	if raw, err := os.ReadFile(itemJSONPath); err == nil {
		previous, err := ParseItemMetadata(raw)
		if err != nil || previous.ItemKey != meta.ItemKey {
			return fmt.Errorf("library: 目标清单无法确认归属，原文件已保留")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return writeItemManifestAtomicWithName(meta, manifestName)
}

func writeItemManifestAtomic(meta ItemMetadata) error {
	return writeItemManifestAtomicWithName(meta, DefaultManifestFileName)
}

func writeItemManifestAtomicWithName(meta ItemMetadata, manifestName string) error {
	if strings.TrimSpace(manifestName) == "" {
		manifestName = DefaultManifestFileName
	}
	itemJSONPath := filepath.Join(meta.ItemDir, manifestName)
	// The folder may have been emptied and removed by an upload (rclone
	// move); the manifest is written into a new one (remote.md §6.1).
	if err := os.MkdirAll(meta.ItemDir, 0o700); err != nil {
		return err
	}
	writeItemJSONHookMu.Lock()
	hook := writeItemJSONHook
	writeItemJSONHookMu.Unlock()
	if hook != nil {
		hook(itemJSONPath)
	}
	return storage.WriteJSONAtomic(itemJSONPath, meta, 0o600)
}

// OnSaved registers fn to run after every committed manifest mutation (SaveItem,
// recording checkpoints, author repair, and index manifest updates) once all
// Store and per-itemDir locks have been released.
func (s *Store) OnSaved(fn func(ItemMetadata)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onSaved = append(s.onSaved, fn)
}

// OnDeleted registers fn to run after an item deletion commits (with locks
// released), receiving the deleted item metadata and whether disk files were
// requested to be deleted.
func (s *Store) OnDeleted(fn func(meta ItemMetadata, deleteFiles bool)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onDeleted = append(s.onDeleted, fn)
}

func (s *Store) upsertItemRowLocked(meta ItemMetadata) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := upsertItemRowTx(tx, meta); err != nil {
		return err
	}
	return tx.Commit()
}

func upsertItemRowTx(tx *sql.Tx, meta ItemMetadata) error {
	SanitizeItemMetadata(&meta)
	jsonBytes, err := json.Marshal(meta)
	if err != nil {
		return err
	}

	summary := strings.TrimSpace(meta.Desc)
	if summary == "" {
		summary = strings.TrimSpace(meta.Text)
	}
	coverPath := ""
	for _, m := range meta.Media {
		if m.Role == "cover" || m.Role == "image" {
			coverPath = filepath.Join(meta.ItemDir, filepath.FromSlash(m.Path))
			break
		}
	}
	if coverPath == "" && len(meta.NotePages) > 0 {
		for _, np := range meta.NotePages {
			cand := np.Image
			if cand == "" {
				cand = np.Cover
			}
			if cand != "" {
				coverPath = filepath.Join(meta.ItemDir, filepath.FromSlash(cand))
				break
			}
		}
	}

	upAvail := 0
	if meta.UpgradeAvailable {
		upAvail = 1
	}
	_, authorUID := NormalizeAuthorUID(meta.Site, meta.Author.UID, meta.Author.Mid)
	authorMid := meta.Author.Mid
	if meta.Site == "bilibili" && authorMid <= 0 && authorUID != "" {
		if n, parseErr := strconv.ParseInt(authorUID, 10, 64); parseErr == nil && n > 0 {
			authorMid = n
		}
	}

	_, err = tx.Exec(`
		INSERT INTO library_items (
			item_key, site, kind, raw_id, mid, author_uid, author_name, author_face,
			title, summary, cover_path, canonical_url, pub_ts, cached_at,
			status, item_dir, total_bytes, upgrade_available, upgrade_hint, json_data
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(item_key) DO UPDATE SET
			mid = excluded.mid,
			author_uid = excluded.author_uid,
			author_name = excluded.author_name,
			author_face = excluded.author_face,
			title = excluded.title,
			summary = excluded.summary,
			cover_path = excluded.cover_path,
			canonical_url = excluded.canonical_url,
			pub_ts = excluded.pub_ts,
			cached_at = excluded.cached_at,
			status = excluded.status,
			item_dir = excluded.item_dir,
			total_bytes = excluded.total_bytes,
			upgrade_available = excluded.upgrade_available,
			upgrade_hint = excluded.upgrade_hint,
			json_data = excluded.json_data
	`,
		meta.ItemKey, meta.Site, meta.Kind, meta.RawID,
		authorMid, authorUID, meta.Author.Name, meta.Author.Face,
		meta.Title, summary, coverPath, meta.URL, meta.PubTs, meta.CachedAt,
		meta.Status, meta.ItemDir, meta.TotalBytes, upAvail, meta.UpgradeHint, string(jsonBytes),
	)
	if err != nil {
		return err
	}

	// Update item_refs for dynamic -> video references.
	if _, err := tx.Exec(`DELETE FROM item_refs WHERE from_key = ?`, meta.ItemKey); err != nil {
		return err
	}
	if meta.Kind == "dynamic" {
		for _, vid := range meta.Videos {
			vidKey := CanonicalItemKey(meta.Site, "video", vid)
			if _, err := tx.Exec(`INSERT OR IGNORE INTO item_refs (from_key, to_key) VALUES (?, ?)`, meta.ItemKey, vidKey); err != nil {
				return err
			}
		}
	}

	_, err = tx.Exec(`
		INSERT INTO feed_items (
			feed_key, site, kind, raw_id, mid, author_uid, author_name, author_face,
			title, summary, cover_url, canonical_url, pub_ts, discovered_at,
			cached, cache_status, item_key
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
		ON CONFLICT(feed_key) DO UPDATE SET
			mid = excluded.mid,
			author_uid = excluded.author_uid,
			author_name = CASE
				WHEN excluded.author_name != ''
				  AND NOT (excluded.site = 'bilibili' AND excluded.mid > 0 AND excluded.author_name = ('UID ' || CAST(excluded.mid AS TEXT)))
				  AND (
				      feed_items.author_name = ''
				      OR (feed_items.site = 'bilibili' AND feed_items.mid > 0 AND feed_items.author_name = ('UID ' || CAST(feed_items.mid AS TEXT)))
				      OR (excluded.site = 'bilibili' AND excluded.mid > 0 AND feed_items.author_name = ('UID ' || CAST(excluded.mid AS TEXT)))
				  )
				THEN excluded.author_name
				ELSE feed_items.author_name
			END,
			author_face = CASE
				WHEN feed_items.author_face = '' AND excluded.author_face != ''
				THEN excluded.author_face
				ELSE feed_items.author_face
			END,
			cached = 1,
			cache_status = excluded.cache_status,
			item_key = excluded.item_key,
			title = CASE WHEN feed_items.title = '' THEN excluded.title ELSE feed_items.title END,
			summary = CASE WHEN feed_items.summary = '' THEN excluded.summary ELSE feed_items.summary END,
			cover_url = CASE WHEN feed_items.cover_url = '' THEN excluded.cover_url ELSE feed_items.cover_url END
	`,
		meta.ItemKey, meta.Site, meta.Kind, meta.RawID,
		authorMid, authorUID, meta.Author.Name, meta.Author.Face,
		meta.Title, summary, coverPath, meta.URL, meta.PubTs, meta.CachedAt,
		meta.Status, meta.ItemKey,
	)
	return err
}

// UpsertFeedEntry inserts or updates an online-discovered item in the unified feed without overwriting existing cache linkage.
func (s *Store) UpsertFeedEntry(entry FeedEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	entry.Site = strings.ToLower(strings.TrimSpace(entry.Site))
	if entry.Site == "" {
		entry.Site = "bilibili"
	}
	if entry.Site == "douyin" && strings.EqualFold(entry.Kind, "note") {
		entry.Kind = "dynamic"
	}
	entry.RawID = NormalizeRawID(entry.Kind, entry.RawID)
	if entry.Site == "weibo" && entry.Kind == "video" {
		entry.RawID = strings.ReplaceAll(entry.RawID, ":", "_")
	}
	entry.FeedKey = CanonicalItemKey(entry.Site, entry.Kind, entry.RawID)
	if entry.DiscoveredAt == "" {
		entry.DiscoveredAt = time.Now().UTC().Format(time.RFC3339)
	}
	_, authorUID := NormalizeAuthorUID(entry.Site, entry.AuthorUID, entry.Mid)
	if entry.Site == "bilibili" && entry.Mid <= 0 && authorUID != "" {
		if n, err := strconv.ParseInt(authorUID, 10, 64); err == nil && n > 0 {
			entry.Mid = n
		}
	}
	entry.CanonicalURL = sanitizeManifestPageURL(entry.CanonicalURL, entry.Site, entry.Kind, entry.RawID, nil)
	switch entry.Site {
	case "douyin":
		if isRemoteOrSignedURL(entry.CoverURL) {
			entry.CoverURL = ""
		}
		if isRemoteOrSignedURL(entry.AuthorFace) {
			entry.AuthorFace = ""
		}
	case "weibo":
		entry.CoverURL = sanitizeWeiboManifestURL(entry.CoverURL)
		entry.AuthorFace = sanitizeWeiboManifestURL(entry.AuthorFace)
	case "x":
		entry.CoverURL = sanitizeXManifestURL(entry.CoverURL)
		entry.AuthorFace = sanitizeXManifestURL(entry.AuthorFace)
	default:
		entry.CoverURL = stripURLQueryAndFragment(entry.CoverURL)
		entry.AuthorFace = stripURLQueryAndFragment(entry.AuthorFace)
	}

	var cachedStatus string
	err := s.db.QueryRow(`SELECT status FROM library_items WHERE item_key = ?`, entry.FeedKey).Scan(&cachedStatus)
	cachedInt := 0
	itemKey := ""
	if err == nil && cachedStatus != "" {
		cachedInt = 1
		itemKey = entry.FeedKey
	}

	_, err = s.db.Exec(`
		INSERT INTO feed_items (
			feed_key, site, kind, raw_id, mid, author_uid, author_name, author_face,
			title, summary, cover_url, canonical_url, pub_ts, discovered_at,
			cached, cache_status, item_key
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(feed_key) DO UPDATE SET
			mid = excluded.mid,
			author_uid = CASE WHEN excluded.author_uid != '' THEN excluded.author_uid ELSE feed_items.author_uid END,
			author_name = CASE
				WHEN excluded.author_name != ''
				  AND NOT (excluded.site = 'bilibili' AND excluded.mid > 0 AND excluded.author_name = ('UID ' || CAST(excluded.mid AS TEXT)))
				THEN excluded.author_name
				WHEN feed_items.author_name != ''
				THEN feed_items.author_name
				ELSE excluded.author_name
			END,
			author_face = CASE WHEN excluded.author_face != '' THEN excluded.author_face ELSE feed_items.author_face END,
			title = excluded.title,
			summary = CASE WHEN excluded.summary != '' THEN excluded.summary ELSE feed_items.summary END,
			cover_url = CASE WHEN excluded.cover_url != '' THEN excluded.cover_url ELSE feed_items.cover_url END,
			canonical_url = CASE WHEN excluded.canonical_url != '' THEN excluded.canonical_url ELSE feed_items.canonical_url END,
			pub_ts = CASE WHEN excluded.pub_ts > 0 THEN excluded.pub_ts ELSE feed_items.pub_ts END,
			cached = CASE WHEN ? = 1 THEN 1 ELSE feed_items.cached END,
			cache_status = CASE WHEN ? != '' THEN ? ELSE feed_items.cache_status END,
			item_key = CASE WHEN ? != '' THEN ? ELSE feed_items.item_key END
	`,
		entry.FeedKey, entry.Site, entry.Kind, entry.RawID,
		entry.Mid, authorUID, entry.AuthorName, entry.AuthorFace,
		entry.Title, entry.Summary, entry.CoverURL, entry.CanonicalURL,
		entry.PubTs, entry.DiscoveredAt,
		cachedInt, cachedStatus, itemKey,
		cachedInt, cachedStatus, cachedStatus, itemKey, itemKey,
	)
	if err == nil {
		s.mutationSeq++
	}
	return err
}

// GetItem retrieves a single cached ItemMetadata by canonical itemKey ("<site>:<kind>:<id>"), short key ("<kind>:<id>"), or rawID.
func (s *Store) GetItem(keyOrID string) (ItemMetadata, bool, error) {
	s.mu.RLock()
	allowMoved := s.allowMovedFiles
	raw, ok, err := s.getItemRawLocked(keyOrID)
	s.mu.RUnlock()
	if err != nil || !ok {
		return ItemMetadata{}, ok, err
	}
	meta, err := decodeRawItemRow(raw, "GetItem", loadParseItemRowHook())
	if err != nil {
		return ItemMetadata{}, false, err
	}
	if !allowMoved {
		refreshItemFileState(&meta)
	}
	return meta, true, nil
}

// GetItemMetaOnly retrieves a single cached ItemMetadata from the SQLite index
// without verifying files on disk (no os.Lstat / EvalSymlinks syscalls).
// Useful for UI card/thumbnail cover lookups where RefreshIndex / States handle
// disk integrity checks.
func (s *Store) GetItemMetaOnly(keyOrID string) (ItemMetadata, bool, error) {
	s.mu.RLock()
	raw, ok, err := s.getItemRawLocked(keyOrID)
	s.mu.RUnlock()
	if err != nil || !ok {
		return ItemMetadata{}, ok, err
	}
	meta, err := decodeRawItemRow(raw, "GetItemMetaOnly", loadParseItemRowHook())
	if err != nil {
		return ItemMetadata{}, false, err
	}
	return meta, true, nil
}

// ListAllItemsMetaOnly returns all indexed ItemMetadata entries directly from
// SQLite without performing any disk verification or file mutation.
func (s *Store) ListAllItemsMetaOnly() ([]ItemMetadata, error) {
	rawRows, _, multiChunk, err := s.scanRawItemRowsChunked("ListAllItemsMetaOnly", "", nil)
	if err != nil {
		return nil, err
	}
	out := decodeRawItemRowsSkipInvalid(rawRows, "ListAllItemsMetaOnly", multiChunk)
	sort.Slice(out, func(i, j int) bool {
		return out[i].ItemKey < out[j].ItemKey
	})
	return out, nil
}

func (s *Store) getItemRawLocked(keyOrID string) (rawItemRow, bool, error) {
	keyOrID = strings.TrimSpace(keyOrID)
	if keyOrID == "" {
		return rawItemRow{}, false, nil
	}
	var r rawItemRow
	var err error
	switch {
	case strings.Count(keyOrID, ":") == 0:
		err = s.db.QueryRow(`
			SELECT json_data, item_dir, status, total_bytes, upgrade_available, upgrade_hint
			FROM library_items
			WHERE item_key = ? OR raw_id = ?
			LIMIT 1
		`, keyOrID, keyOrID).Scan(&r.jsonData, &r.itemDir, &r.status, &r.totalBytes, &r.upAvail, &r.upHint)
	case strings.Count(keyOrID, ":") == 1 || strings.HasPrefix(strings.ToLower(keyOrID), "live:"):
		err = s.db.QueryRow(`
			SELECT json_data, item_dir, status, total_bytes, upgrade_available, upgrade_hint
			FROM library_items
			WHERE item_key = ? OR item_key = ?
			LIMIT 1
		`, keyOrID, "bilibili:"+keyOrID).Scan(&r.jsonData, &r.itemDir, &r.status, &r.totalBytes, &r.upAvail, &r.upHint)
	default:
		normKey := normalizeLookupKey(keyOrID)
		err = s.db.QueryRow(`
			SELECT json_data, item_dir, status, total_bytes, upgrade_available, upgrade_hint
			FROM library_items
			WHERE item_key = ?
			LIMIT 1
		`, normKey).Scan(&r.jsonData, &r.itemDir, &r.status, &r.totalBytes, &r.upAvail, &r.upHint)
	}
	if err != nil {
		if err == sql.ErrNoRows {
			return rawItemRow{}, false, nil
		}
		return rawItemRow{}, false, err
	}
	return r, true, nil
}

func (s *Store) getItemLocked(keyOrID string) (ItemMetadata, bool, error) {
	r, ok, err := s.getItemRawLocked(keyOrID)
	if err != nil || !ok {
		return ItemMetadata{}, ok, err
	}
	meta, err := ParseItemMetadata([]byte(r.jsonData))
	if err != nil {
		return ItemMetadata{}, false, err
	}
	applyRowRuntimeFields(&meta, r.itemDir, r.status, r.totalBytes, r.upAvail, r.upHint)
	return meta, true, nil
}

func normalizeLookupKey(k string) string {
	lower := strings.ToLower(k)
	if strings.HasPrefix(lower, "douyin:note:") {
		return "douyin:dynamic:" + k[len("douyin:note:"):]
	}
	if strings.HasPrefix(lower, "weibo:video:") {
		return "weibo:video:" + strings.ReplaceAll(k[len("weibo:video:"):], ":", "_")
	}
	return k
}

func refreshItemFileState(meta *ItemMetadata) {
	// Strictly read-only: read paths (GetItem, ListItems, FeedPage,
	// UpgradeCandidates, States) must NEVER move, rename, or delete swap
	// directories or files on disk (issue #291).
	if missing, actualBytes := verifyItemFiles(meta.ItemDir, meta, false); missing && meta.Status != "recording" {
		meta.Status = "missing_files"
		meta.TotalBytes = actualBytes
	}
}

func (s *Store) fetchRawItemsBatchLocked(itemKeys, rawIDs []string) []rawKeyedItemRow {
	const chunkSize = 400
	var out []rawKeyedItemRow
	queryChunk := func(col string, vals []string) {
		for start := 0; start < len(vals); start += chunkSize {
			end := min(start+chunkSize, len(vals))
			chunk := vals[start:end]
			ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
			args := make([]any, len(chunk))
			for i, v := range chunk {
				args[i] = v
			}
			rows, err := s.db.Query(`SELECT item_key, raw_id, json_data, item_dir, status, total_bytes, upgrade_available, upgrade_hint FROM library_items WHERE `+col+` IN (`+ph+`)`, args...)
			if err != nil {
				continue
			}
			for rows.Next() {
				var r rawKeyedItemRow
				if err := rows.Scan(&r.itemKey, &r.rawID, &r.jsonData, &r.itemDir, &r.status, &r.totalBytes, &r.upAvail, &r.upHint); err != nil {
					continue
				}
				out = append(out, r)
			}
			_ = rows.Close()
		}
	}
	if len(itemKeys) > 0 {
		queryChunk("item_key", itemKeys)
	}
	if len(rawIDs) > 0 {
		queryChunk("raw_id", rawIDs)
	}
	return out
}

func decodeRawKeyedBatch(rawBatch []rawKeyedItemRow, byKey, byRaw map[string]ItemMetadata, op string, hook func(string)) {
	for i := range rawBatch {
		r := rawBatch[i]
		rawBatch[i].jsonData = ""
		meta, err := decodeRawItemRow(r.rawItemRow, op, hook)
		if err != nil {
			continue
		}
		byKey[r.itemKey] = meta
		if _, exists := byRaw[r.rawID]; !exists {
			byRaw[r.rawID] = meta
		}
	}
}

// States computes batch DotState for the given item keys (FR-CACHE-004).
func (s *Store) States(keys []string) map[string]DotState {
	out := make(map[string]DotState, len(keys))
	if len(keys) == 0 {
		return out
	}

	seenKey := make(map[string]bool, len(keys))
	seenRaw := make(map[string]bool)
	var itemKeys, rawIDs []string
	addKey := func(k string) {
		if k != "" && !seenKey[k] {
			seenKey[k] = true
			itemKeys = append(itemKeys, k)
		}
	}
	for _, raw := range keys {
		k := strings.TrimSpace(raw)
		if k == "" {
			continue
		}
		switch {
		case strings.Count(k, ":") == 0:
			addKey(k)
			if !seenRaw[k] {
				seenRaw[k] = true
				rawIDs = append(rawIDs, k)
			}
		case strings.Count(k, ":") == 1 || strings.HasPrefix(strings.ToLower(k), "live:"):
			addKey(k)
			addKey("bilibili:" + k)
		default:
			addKey(normalizeLookupKey(k))
		}
	}

	byKey := make(map[string]ItemMetadata, len(itemKeys))
	byRaw := make(map[string]ItemMetadata, len(rawIDs))

	s.mu.RLock()
	allowMoved := s.allowMovedFiles
	rawBatch := s.fetchRawItemsBatchLocked(itemKeys, rawIDs)
	s.mu.RUnlock()

	hook := loadParseItemRowHook()
	decodeRawKeyedBatch(rawBatch, byKey, byRaw, "States", hook)

	// Fetch any videos referenced by matched dynamics in one extra batched query.
	var refKeys []string
	seenRef := make(map[string]bool)
	for _, meta := range byKey {
		if meta.Kind == "dynamic" && len(meta.Videos) > 0 {
			for _, vid := range meta.Videos {
				vk := CanonicalItemKey(meta.Site, "video", vid)
				if _, ok := byKey[vk]; !ok && !seenRef[vk] {
					seenRef[vk] = true
					refKeys = append(refKeys, vk)
				}
			}
		}
	}
	if len(refKeys) > 0 {
		s.mu.RLock()
		refBatch := s.fetchRawItemsBatchLocked(refKeys, nil)
		s.mu.RUnlock()
		decodeRawKeyedBatch(refBatch, byKey, byRaw, "States", hook)
	}

	// Refresh on-disk file state outside the store lock once per unique item.
	if !allowMoved {
		for k, meta := range byKey {
			refreshItemFileState(&meta)
			byKey[k] = meta
		}
		for r, meta := range byRaw {
			if updated, ok := byKey[meta.ItemKey]; ok {
				byRaw[r] = updated
			}
		}
	}

	lookup := func(k string) (ItemMetadata, bool) {
		k = strings.TrimSpace(k)
		if k == "" {
			return ItemMetadata{}, false
		}
		switch {
		case strings.Count(k, ":") == 0:
			if m, ok := byKey[k]; ok {
				return m, true
			}
			m, ok := byRaw[k]
			return m, ok
		case strings.Count(k, ":") == 1 || strings.HasPrefix(strings.ToLower(k), "live:"):
			if m, ok := byKey[k]; ok {
				return m, true
			}
			m, ok := byKey["bilibili:"+k]
			return m, ok
		default:
			m, ok := byKey[normalizeLookupKey(k)]
			return m, ok
		}
	}

	for _, k := range keys {
		meta, ok := lookup(k)
		if !ok {
			out[k] = DotState{Key: k, Dot: "none", Label: "未缓存"}
			continue
		}
		dot := ComputeDotState(meta)
		if meta.Kind == "dynamic" && len(meta.Videos) > 0 {
			for _, vid := range meta.Videos {
				vMeta, vOk := byKey[CanonicalItemKey(meta.Site, "video", vid)]
				if !vOk {
					dot.Dot = "red"
					dot.Label = "引用视频缺失"
					break
				}
				vDot := ComputeDotState(vMeta)
				if vDot.Dot == "red" {
					dot.Dot = "red"
					dot.Label = vDot.Label
					break
				}
				if vDot.Dot == "yellow" && dot.Dot == "green" {
					dot.Dot = "yellow"
					dot.Label = vDot.Label
				}
			}
		}
		dot.Key = k
		out[k] = dot
	}
	return out
}

// MigrateCacheDir changes the active cache directory, optionally moving registered files to newDir,
// while preserving any user-owned files in the old directory and keeping old roots browsable.
func (s *Store) MigrateCacheDir(newDir string, moveExisting bool) (RebuildReport, error) {
	return s.MigrateCacheDirWithPersistence(newDir, moveExisting, nil)
}

// MigrateCacheDirWithPersistence commits the caller's settings before any old
// registered file is removed. On persistence failure, only new copies roll back.
func (s *Store) MigrateCacheDirWithPersistence(newDir string, moveExisting bool, persist func() error) (RebuildReport, error) {
	return s.MigrateCacheDirContext(context.Background(), newDir, moveExisting, CacheMigrationOptions{
		Persist: persist,
	})
}

// MigrateCacheDirContext changes the active cache directory with context
// cancellation and live progress reporting. Cancellation before settings are
// committed rolls back all newly copied files while leaving originals intact.
func (s *Store) MigrateCacheDirContext(ctx context.Context, newDir string, moveExisting bool, opts CacheMigrationOptions) (RebuildReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !moveExisting {
		if err := ctx.Err(); err != nil {
			return RebuildReport{}, err
		}
		return RebuildReport{}, s.ChangeCacheDir(newDir, opts.Persist)
	}
	return s.moveRegisteredCacheContext(ctx, newDir, opts)
}

func (s *Store) listAllRawItemsLocked() ([]rawItemRow, error) {
	rows, err := s.db.Query(`SELECT json_data, item_dir, status, total_bytes, upgrade_available, upgrade_hint FROM library_items`)
	if err != nil {
		return nil, err
	}
	rawRows, scanErr := scanRawItemRows(rows)
	_ = rows.Close()
	if scanErr != nil {
		return nil, scanErr
	}
	return rawRows, nil
}
