package live

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/settings"
)

const (
	// LiveStagingRelDir is the channel-isolated relative directory under DataDir
	// storing temporary .part files while live recordings buffer on SSD before
	// single-pass streaming Defragment to the target drive.
	LiveStagingRelDir = "cache/live-staging"

	defaultStagingMinEnterBytes uint64 = 10 << 30 // 10 GiB required to start a staged part
	defaultStagingLowWaterBytes uint64 = 8 << 30  // 8 GiB mid-part clean rollover watermark
	defaultDiskCheckInterval           = 5 * time.Second
)

// StorageDriveType matches Windows GetDriveTypeW values cross-platform.
type StorageDriveType uint32

const (
	DriveTypeUnknown   StorageDriveType = 0
	DriveTypeNoRootDir StorageDriveType = 1
	DriveTypeRemovable StorageDriveType = 2
	DriveTypeFixed     StorageDriveType = 3
	DriveTypeRemote    StorageDriveType = 4
	DriveTypeCDROM     StorageDriveType = 5
	DriveTypeRAMDisk   StorageDriveType = 6
)

// StorageBusType matches Windows STORAGE_BUS_TYPE enum values cross-platform.
type StorageBusType uint32

const (
	BusTypeUnknown StorageBusType = 0
	BusType1394    StorageBusType = 4
	BusTypeUsb     StorageBusType = 7
	BusTypeSd      StorageBusType = 12
	BusTypeMmc     StorageBusType = 13
	BusTypeNvme    StorageBusType = 17
)

// VolumeStorageInfo describes volume identity and physical media traits
// discovered via non-admin OS queries.
type VolumeStorageInfo struct {
	VolumeID          string
	DriveType         StorageDriveType
	SeekPenaltyKnown  bool
	IncursSeekPenalty bool
	BusTypeKnown      bool
	BusType           StorageBusType
}

type stagedPartTrack struct {
	partPath   string
	destDir    string
	destVolKey string
	bytes      int64
}

// LiveStagingRoot returns the channel-isolated live staging root inside dataDir.
func LiveStagingRoot(dataDir string) string {
	clean := filepath.Clean(strings.TrimSpace(dataDir))
	if clean == "" || clean == "." {
		return ""
	}
	return filepath.Join(clean, filepath.FromSlash(LiveStagingRelDir))
}

// StagingItemHash returns the deterministic 16-hex-char directory name derived
// from a canonical live itemKey without leaking any local path into item.json.
func StagingItemHash(itemKey string) string {
	key := strings.TrimSpace(itemKey)
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// StagingDirForItem returns the per-item staging directory under stagingRoot.
func StagingDirForItem(stagingRoot, itemKey string) string {
	root := filepath.Clean(strings.TrimSpace(stagingRoot))
	if root == "" || root == "." {
		return ""
	}
	h := StagingItemHash(itemKey)
	if h == "" {
		return ""
	}
	return filepath.Join(root, h)
}

// StagingPartPath returns the deterministic staged path for a live pending part
// filename (e.g. "part-001.mp4.part"). Returns empty string if inputs are invalid.
func StagingPartPath(stagingRoot, itemKey, rel string) string {
	dir := StagingDirForItem(stagingRoot, itemKey)
	if dir == "" {
		return ""
	}
	rel = strings.TrimSpace(rel)
	if rel == "" || strings.ContainsAny(rel, `/\:`) || rel == "." || rel == ".." || !strings.HasSuffix(strings.ToLower(rel), ".part") {
		return ""
	}
	if filepath.Base(rel) != rel {
		return ""
	}
	return filepath.Join(dir, rel)
}

func isExternalSlowBus(bus StorageBusType) bool {
	switch bus {
	case BusTypeUsb, BusTypeSd, BusTypeMmc, BusType1394:
		return true
	default:
		return false
	}
}

func isHex16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// shouldUseLiveStaging decides whether a live recording part targeting targetInfo
// should buffer on stagingInfo given the user's staging mode and staging free space.
func shouldUseLiveStaging(
	mode string,
	stagingInfo VolumeStorageInfo,
	targetInfo VolumeStorageInfo,
	stagingFreeBytes uint64,
	minEnterBytes uint64,
) (bool, string) {
	normMode := strings.ToLower(strings.TrimSpace(mode))
	if normMode == "" {
		normMode = settings.LiveStagingAuto
	}
	if normMode == settings.LiveStagingOff {
		return false, "mode_off"
	}
	if stagingInfo.VolumeID != "" && targetInfo.VolumeID != "" && strings.EqualFold(stagingInfo.VolumeID, targetInfo.VolumeID) {
		return false, "same_volume"
	}
	if minEnterBytes > 0 && stagingFreeBytes < minEnterBytes {
		return false, "staging_low_space"
	}
	if normMode == settings.LiveStagingOn {
		return true, "mode_on"
	}
	// Auto mode: staging volume must be confirmed SSD (IncursSeekPenalty == false).
	if !stagingInfo.SeekPenaltyKnown || stagingInfo.IncursSeekPenalty {
		return false, "staging_not_ssd"
	}
	if targetInfo.DriveType == DriveTypeRemote {
		return true, "auto_remote"
	}
	if stagingInfo.VolumeID == "" || targetInfo.VolumeID == "" {
		return false, "unknown_volume"
	}
	if targetInfo.SeekPenaltyKnown && targetInfo.IncursSeekPenalty {
		return true, "auto_hdd"
	}
	if !targetInfo.SeekPenaltyKnown && targetInfo.BusTypeKnown && isExternalSlowBus(targetInfo.BusType) {
		return true, "auto_usb_bridge"
	}
	return false, "auto_target_fast"
}

func normalizeDestVolKey(volID, dir string) string {
	if v := strings.ToLower(strings.TrimSpace(volID)); v != "" {
		return v
	}
	if vol := strings.ToLower(strings.TrimSpace(filepath.VolumeName(filepath.Clean(dir)))); vol != "" {
		return "vol:" + vol
	}
	return ""
}

// SetStagingRoot configures the channel-isolated SSD staging directory (typically
// <DataDir>/cache/live-staging). Passing an empty path disables staging.
func (m *Manager) SetStagingRoot(dir string) {
	clean := strings.TrimSpace(dir)
	if clean != "" {
		clean = filepath.Clean(clean)
	}
	m.mu.Lock()
	m.stagingRoot = clean
	if clean != "" && !m.stagingSweepExplicit {
		m.stagingSweepAllowed = true
	}
	m.mu.Unlock()
}

// SetStagingSweepAllowed controls whether startup orphan staging cleanup may run
// after recoverOrphanParts (should only be true when library.db is healthy).
func (m *Manager) SetStagingSweepAllowed(allowed bool) {
	m.mu.Lock()
	m.stagingSweepAllowed = allowed
	m.stagingSweepExplicit = true
	m.mu.Unlock()
}

func (m *Manager) stagingRootDir() string {
	m.mu.Lock()
	root := m.stagingRoot
	m.mu.Unlock()
	return root
}

func (m *Manager) stagingPartPath(itemKey, rel string) string {
	root := m.stagingRootDir()
	if root == "" {
		return ""
	}
	return StagingPartPath(root, itemKey, rel)
}

func (m *Manager) diskCheckIntervalDur() time.Duration {
	m.mu.Lock()
	d := m.diskCheckInterval
	m.mu.Unlock()
	if d <= 0 {
		return defaultDiskCheckInterval
	}
	return d
}

func (m *Manager) choosePartPath(sess *recordSession, itemPartPath, stagedPath string) (partPath string, isStaged bool, destVolKey string) {
	m.mu.Lock()
	root := m.stagingRoot
	mode := strings.ToLower(strings.TrimSpace(m.liveSettings.StagingMode))
	probeFn := m.volumeProbeFunc
	freeFn := m.freeBytesFunc
	minEnter := m.stagingMinEnterBytes
	m.mu.Unlock()

	if root == "" || stagedPath == "" {
		return itemPartPath, false, ""
	}
	if mode == "" {
		mode = settings.LiveStagingAuto
	}
	if mode == settings.LiveStagingOff {
		return itemPartPath, false, ""
	}
	if probeFn == nil {
		probeFn = probeVolumeStorage
	}
	if minEnter == 0 {
		minEnter = defaultStagingMinEnterBytes
	}

	stagingInfo := probeFn(root)
	targetInfo := probeFn(sess.itemDir)

	var stagingFree uint64
	if freeFn != nil {
		freeBytes, err := freeFn(root)
		if err != nil {
			m.logEvent("WARN", "live staging fallback: site=%s room=%s part=%s reason=staging_stat_err",
				liveLogSite(sess), liveLogRoom(sess), filepath.Base(itemPartPath))
			return itemPartPath, false, ""
		}
		stagingFree = freeBytes
	} else {
		stagingFree = minEnter
	}

	use, reason := shouldUseLiveStaging(mode, stagingInfo, targetInfo, stagingFree, minEnter)
	if !use {
		if reason == "staging_low_space" {
			m.logEvent("INFO", "live staging fallback: site=%s room=%s part=%s reason=%s",
				liveLogSite(sess), liveLogRoom(sess), filepath.Base(itemPartPath), reason)
		}
		return itemPartPath, false, ""
	}

	m.logEvent("INFO", "live staging enabled: site=%s room=%s part=%s reason=%s",
		liveLogSite(sess), liveLogRoom(sess), filepath.Base(stagedPath), reason)
	return stagedPath, true, normalizeDestVolKey(targetInfo.VolumeID, sess.itemDir)
}

func (m *Manager) registerStagedPart(partPath, destDir, destVolKey string) {
	key := cleanLiveDirKey(partPath)
	if key == "" {
		return
	}
	m.mu.Lock()
	if m.stagedParts == nil {
		m.stagedParts = make(map[string]*stagedPartTrack)
	}
	m.stagedParts[key] = &stagedPartTrack{
		partPath:   filepath.Clean(partPath),
		destDir:    filepath.Clean(destDir),
		destVolKey: destVolKey,
	}
	m.mu.Unlock()
}

func (m *Manager) isTrackedStagedPart(partPath string) bool {
	key := cleanLiveDirKey(partPath)
	if key == "" {
		return false
	}
	m.mu.Lock()
	_, ok := m.stagedParts[key]
	m.mu.Unlock()
	return ok
}

func (m *Manager) updateStagedPartBytesLocked(partPath string, bytes int64) {
	if bytes < 0 {
		return
	}
	key := cleanLiveDirKey(partPath)
	if key == "" {
		return
	}
	if tr, ok := m.stagedParts[key]; ok {
		tr.bytes = bytes
	}
}

func (m *Manager) updateStagedPartBytes(partPath string, bytes int64) {
	m.mu.Lock()
	m.updateStagedPartBytesLocked(partPath, bytes)
	m.mu.Unlock()
}

func (m *Manager) unregisterStagedPart(partPath string) {
	key := cleanLiveDirKey(partPath)
	if key == "" {
		return
	}
	m.mu.Lock()
	delete(m.stagedParts, key)
	m.mu.Unlock()
}

func (m *Manager) stagedBytesForDir(dir string) uint64 {
	m.mu.Lock()
	if len(m.stagedParts) == 0 {
		m.mu.Unlock()
		return 0
	}
	probeFn := m.volumeProbeFunc
	m.mu.Unlock()

	if probeFn == nil {
		probeFn = probeVolumeStorage
	}
	volKey := normalizeDestVolKey(probeFn(dir).VolumeID, dir)

	m.mu.Lock()
	defer m.mu.Unlock()
	var sum uint64
	for _, tr := range m.stagedParts {
		if tr == nil || tr.bytes <= 0 {
			continue
		}
		if volKey != "" && tr.destVolKey != "" {
			if strings.EqualFold(volKey, tr.destVolKey) {
				sum += uint64(tr.bytes)
			}
		} else if cleanLiveDirKey(tr.destDir) == cleanLiveDirKey(dir) {
			sum += uint64(tr.bytes)
		}
	}
	return sum
}

func (m *Manager) checkStagingLowWater() (bool, uint64) {
	m.mu.Lock()
	root := m.stagingRoot
	freeFn := m.freeBytesFunc
	lowWater := m.stagingLowWaterBytes
	m.mu.Unlock()
	if root == "" || freeFn == nil {
		return false, 0
	}
	if lowWater == 0 {
		lowWater = defaultStagingLowWaterBytes
	}
	free, err := freeFn(root)
	if err != nil {
		return false, 0
	}
	return free < lowWater, free
}

func (m *Manager) hasActiveSessionForItemKeyLocked(itemKey string) bool {
	if itemKey == "" {
		return false
	}
	for _, sess := range m.sessions {
		if sess != nil && sess.itemMeta.ItemKey == itemKey {
			return true
		}
	}
	for _, sess := range m.douyinSessions {
		if sess != nil && sess.itemMeta.ItemKey == itemKey {
			return true
		}
	}
	return false
}

func (m *Manager) hasActiveSessionForHashLocked(hash string) bool {
	if hash == "" {
		return false
	}
	for _, sess := range m.sessions {
		if sess != nil && StagingItemHash(sess.itemMeta.ItemKey) == hash {
			return true
		}
	}
	for _, sess := range m.douyinSessions {
		if sess != nil && StagingItemHash(sess.itemMeta.ItemKey) == hash {
			return true
		}
	}
	return false
}

// CleanupStagingForItem removes any staged .part files belonging to itemKey
// (called when a live library item is deleted from disk). Active recording
// sessions and symlinked directories/files are never touched.
func (m *Manager) CleanupStagingForItem(itemKey string) {
	itemKey = strings.TrimSpace(itemKey)
	if itemKey == "" {
		return
	}
	m.mu.Lock()
	root := m.stagingRoot
	active := m.hasActiveSessionForItemKeyLocked(itemKey)
	m.mu.Unlock()
	if root == "" || active {
		return
	}
	if !isSafeRealDir(root) {
		return
	}
	dir := StagingDirForItem(root, itemKey)
	if dir == "" || !isSafeRealDir(dir) {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".part") {
			continue
		}
		full := filepath.Join(dir, name)
		if !isSafeRealRegularFile(full) {
			continue
		}
		m.mu.Lock()
		stillActive := m.hasActiveSessionForItemKeyLocked(itemKey)
		_, tracked := m.stagedParts[cleanLiveDirKey(full)]
		m.mu.Unlock()
		if stillActive || tracked {
			continue
		}
		_ = removeFileWithRetry(full)
	}
	_ = os.Remove(dir)
}

type stagingSweepCandidate struct {
	hashName string
	subDir   string
	fileName string
	fullPath string
}

// sweepOrphanStaging removes unreferenced .part files left in <DataDir>/cache/live-staging/
// after startup recoverOrphanParts completes, strictly when library.db is healthy.
//
// Safety invariant against concurrent live recordings and recovery:
//  1. Disk candidates are snapshotted FIRST (ReadDir(root) + ReadDir(subDir)) before
//     querying library.db and Manager state. Because recorder.go always persists
//     PendingParts before creating any .part file, any valid .part present in the disk
//     snapshot MUST already be visible in the subsequent consistent library.db query or
//     active/recovering state, while any .part created after the disk snapshot is absent
//     from candidates and never touched.
//  2. library.db live pending parts are read in a single lock-held SQLite query
//     (ListLiveStagingRefs) with zero OFFSET pagination drift across >200 live items.
//  3. Active sessions, tracked stagedParts, and active recoveringDirs are all protected.
func (m *Manager) sweepOrphanStaging(ctx context.Context) {
	if ctx != nil && ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	root := m.stagingRoot
	allowed := m.stagingSweepAllowed
	stopping := m.stopping
	migBlocked := m.migrationBlocked
	afterScanHook := m.testAfterSweepDiskScan
	m.mu.Unlock()
	if root == "" || !allowed || stopping || migBlocked || m.lib == nil {
		return
	}
	if !isSafeRealDir(root) {
		return
	}
	topEntries, err := os.ReadDir(root)
	if err != nil || len(topEntries) == 0 {
		return
	}

	// Step 1: Snapshot existing .part candidates and hex16 subdirs on disk FIRST.
	var candidates []stagingSweepCandidate
	var hexSubDirs []struct {
		hashName string
		subDir   string
	}
	for _, sub := range topEntries {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		hashName := sub.Name()
		if !isHex16(hashName) {
			continue
		}
		subDir := filepath.Join(root, hashName)
		if !isSafeRealDir(subDir) {
			continue
		}
		files, rErr := os.ReadDir(subDir)
		if rErr != nil {
			continue
		}
		hexSubDirs = append(hexSubDirs, struct {
			hashName string
			subDir   string
		}{hashName: hashName, subDir: subDir})
		for _, f := range files {
			if ctx != nil && ctx.Err() != nil {
				return
			}
			fileName := f.Name()
			if !strings.HasSuffix(strings.ToLower(fileName), ".part") {
				continue
			}
			full := filepath.Join(subDir, fileName)
			if !isSafeRealRegularFile(full) {
				continue
			}
			candidates = append(candidates, stagingSweepCandidate{
				hashName: hashName,
				subDir:   subDir,
				fileName: fileName,
				fullPath: full,
			})
		}
	}
	if len(hexSubDirs) == 0 {
		return
	}
	if afterScanHook != nil {
		afterScanHook()
	}

	// Step 2: Single consistent lock-held read of all live staging refs in library.db
	// (zero OFFSET pagination drift).
	if ctx != nil && ctx.Err() != nil {
		return
	}
	refs, listErr := m.lib.ListLiveStagingRefs()
	if listErr != nil {
		// Abort conservatively if library.db query fails.
		return
	}
	protectedParts := make(map[string]map[string]bool)
	dirToHash := make(map[string]string, len(refs))
	for _, ref := range refs {
		h := StagingItemHash(ref.ItemKey)
		if h == "" {
			continue
		}
		if dirKey := cleanLiveDirKey(ref.ItemDir); dirKey != "" {
			dirToHash[dirKey] = h
		}
		if len(ref.PendingParts) == 0 && ref.PendingFile == "" {
			continue
		}
		if protectedParts[h] == nil {
			protectedParts[h] = make(map[string]bool, len(ref.PendingParts)+1)
		}
		for _, rel := range ref.PendingParts {
			if strings.TrimSpace(rel) != "" {
				protectedParts[h][strings.ToLower(filepath.Base(rel))] = true
			}
		}
		if ref.PendingFile != "" {
			protectedParts[h][strings.ToLower(filepath.Base(ref.PendingFile))] = true
		}
	}

	// Step 3: Snapshot active sessions, tracked staged parts, and active recovery dirs.
	protectedDirs := make(map[string]bool)
	m.mu.Lock()
	if m.stopping || m.migrationBlocked {
		m.mu.Unlock()
		return
	}
	for _, sess := range m.sessions {
		if sess != nil {
			if h := StagingItemHash(sess.itemMeta.ItemKey); h != "" {
				protectedDirs[h] = true
			}
		}
	}
	for _, sess := range m.douyinSessions {
		if sess != nil {
			if h := StagingItemHash(sess.itemMeta.ItemKey); h != "" {
				protectedDirs[h] = true
			}
		}
	}
	for _, tr := range m.stagedParts {
		if tr != nil {
			protectedDirs[filepath.Base(filepath.Dir(tr.partPath))] = true
		}
	}
	for recDir := range m.recoveringDirs {
		if h, ok := dirToHash[recDir]; ok && h != "" {
			protectedDirs[h] = true
		} else {
			// A recovery directory is active whose item is not mapped in dirToHash:
			// abort conservatively so we never race with an in-flight recovery.
			m.mu.Unlock()
			return
		}
	}
	m.mu.Unlock()

	isHashBusyLocked := func(hashName, fullPath string) bool {
		if m.stopping || m.migrationBlocked || m.hasActiveSessionForHashLocked(hashName) {
			return true
		}
		if fullPath != "" {
			if _, tracked := m.stagedParts[cleanLiveDirKey(fullPath)]; tracked {
				return true
			}
		}
		for recDir := range m.recoveringDirs {
			h, ok := dirToHash[recDir]
			if !ok || h == hashName {
				return true
			}
		}
		return false
	}

	// Step 4: Remove only unreferenced candidates and prune empty hex16 subdirs.
	removed := 0
	for _, cand := range candidates {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		if protectedDirs[cand.hashName] || protectedParts[cand.hashName][strings.ToLower(cand.fileName)] {
			continue
		}
		if !isSafeRealRegularFile(cand.fullPath) {
			continue
		}
		m.mu.Lock()
		busy := isHashBusyLocked(cand.hashName, cand.fullPath)
		m.mu.Unlock()
		if busy {
			continue
		}
		if err := os.Remove(cand.fullPath); err == nil {
			removed++
		}
	}
	for _, d := range hexSubDirs {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		if protectedDirs[d.hashName] {
			continue
		}
		m.mu.Lock()
		busy := isHashBusyLocked(d.hashName, "")
		m.mu.Unlock()
		if busy {
			continue
		}
		_ = os.Remove(d.subDir)
	}
	if removed > 0 {
		m.logEvent("INFO", "live staging sweep: removed=%d", removed)
	}
}
